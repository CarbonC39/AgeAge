package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"ageage/internal/netpolicy"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

var (
	ErrUploadTooLarge   = errors.New("file exceeds the homeserver upload limit")
	ErrDownloadTooLarge = errors.New("file exceeds the download limit")
	mediaIDPattern      = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	serverHostPattern   = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)
)

// MediaClient streams media through the Matrix homeserver and validates external redirects.
type MediaClient struct {
	Client            *mautrix.Client
	externalTransport http.RoundTripper
	ValidateURL       func(context.Context, *url.URL) error

	uploadLimit atomic.Pointer[uploadConfig]
}

type uploadConfig struct {
	Size *int64 `json:"m.upload.size"`
}

// FetchUploadLimit returns the cached homeserver limit, or zero if it is unavailable.
func (m *MediaClient) FetchUploadLimit(ctx context.Context) int64 {
	limit, _ := m.fetchUploadLimit(ctx)
	if limit == nil {
		return 0
	}
	return *limit
}

func (m *MediaClient) fetchUploadLimit(ctx context.Context) (*int64, error) {
	if m == nil || m.Client == nil {
		return nil, errors.New("Matrix media client is unavailable")
	}
	if cached := m.uploadLimit.Load(); cached != nil {
		return cached.Size, nil
	}
	var data uploadConfig
	get := func(path mautrix.PrefixableURLPath) error {
		client := m.httpClient()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		_, err := m.Client.MakeFullRequest(ctx, mautrix.FullRequest{
			Method: http.MethodGet, URL: m.Client.BuildURL(path), ResponseJSON: &data, Client: &client,
		})
		return err
	}
	err := get(mautrix.ClientURLPath{"v1", "media", "config"})
	if unsupportedEndpoint(err) {
		err = get(mautrix.MediaURLPath{"v3", "config"})
	}
	if err != nil && !unsupportedEndpoint(err) {
		return nil, fmt.Errorf("fetch Matrix upload limit: %w", err)
	}
	if data.Size != nil && *data.Size < 0 {
		return nil, errors.New("Matrix homeserver returned a negative upload limit")
	}
	m.uploadLimit.CompareAndSwap(nil, &data)
	return m.uploadLimit.Load().Size, nil
}

func (m *MediaClient) checkUpload(ctx context.Context, size int64) error {
	if size < 0 {
		return errors.New("media upload requires a known size")
	}
	limit, err := m.fetchUploadLimit(ctx)
	if err != nil {
		return err
	}
	if limit != nil && size > *limit {
		return ErrUploadTooLarge
	}
	return nil
}

// Upload sends a file of known size and returns its Matrix content URI.
func (m *MediaClient) Upload(ctx context.Context, filename, mime string, r io.Reader, size int64) (string, error) {
	if r == nil {
		return "", errors.New("media upload requires a reader")
	}
	if err := m.checkUpload(ctx, size); err != nil {
		return "", err
	}
	client := m.httpClient()
	client.Timeout = transferTimeout(size)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if mime == "" {
		mime = "application/octet-stream"
	}
	uploadURL := m.Client.BuildURL(mautrix.MediaURLPath{"v3", "upload"})
	if filename != "" {
		uploadURL = m.Client.BuildURLWithQuery(mautrix.MediaURLPath{"v3", "upload"}, map[string]string{"filename": filename})
	}
	var response mautrix.RespMediaUpload
	_, err := m.Client.MakeFullRequest(ctx, mautrix.FullRequest{
		Method:        http.MethodPost,
		URL:           uploadURL,
		Headers:       http.Header{"Content-Type": []string{mime}},
		RequestBody:   io.LimitReader(r, size),
		RequestLength: size,
		ResponseJSON:  &response,
		MaxAttempts:   1,
		Client:        &client,
	})
	if err != nil {
		return "", fmt.Errorf("upload Matrix media: %w", err)
	}
	uri := response.ContentURI.String()
	if _, err := parseMXC(uri); err != nil {
		return "", fmt.Errorf("read Matrix upload response: %w", err)
	}
	return uri, nil
}

func parseMXC(raw string) (id.ContentURI, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "mxc" || u.User != nil || u.Opaque != "" || u.RawQuery != "" ||
		u.ForceQuery || strings.ContainsAny(raw, "#%") || u.Hostname() == "" ||
		!mediaIDPattern.MatchString(strings.TrimPrefix(u.Path, "/")) {
		return id.ContentURI{}, errors.New("invalid Matrix content URI")
	}
	host := u.Hostname()
	if net.ParseIP(host) == nil && (!serverHostPattern.MatchString(host) || strings.HasPrefix(u.Host, "[")) {
		return id.ContentURI{}, errors.New("invalid Matrix media server name")
	}
	if u.Port() != "" || strings.HasSuffix(u.Host, ":") {
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return id.ContentURI{}, errors.New("invalid Matrix media server port")
		}
	}
	return id.ContentURI{Homeserver: u.Host, FileID: strings.TrimPrefix(u.Path, "/")}, nil
}

func unsupportedEndpoint(err error) bool {
	var httpErr mautrix.HTTPError
	return errors.As(err, &httpErr) && endpointUnsupported(httpErr.Response, httpErr.RespError)
}

func endpointUnsupported(response *http.Response, matrixErr *mautrix.RespError) bool {
	if response == nil {
		return false
	}
	if matrixErr == nil || matrixErr.ErrCode == "" {
		return response.StatusCode == http.StatusNotFound
	}
	if matrixErr.ErrCode != "M_UNRECOGNIZED" {
		return false
	}
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func (m *MediaClient) httpClient() http.Client {
	if m.Client.Client != nil {
		return *m.Client.Client
	}
	return *http.DefaultClient
}

// Allow 30s for setup plus transfer at 128 KiB/s, bounded even for
// untrusted sizes. A shorter caller context still cancels the request.
func transferTimeout(bytes int64) time.Duration {
	seconds := min(max(bytes, 0)/(128<<10), 570)
	return (30 + time.Duration(seconds)) * time.Second
}

// Download returns a bounded stream. The caller must close it.
func (m *MediaClient) Download(ctx context.Context, mxcURI string, maxBytes int64) (io.ReadCloser, error) {
	if m == nil || m.Client == nil {
		return nil, errors.New("Matrix media client is unavailable")
	}
	uri, err := parseMXC(mxcURI)
	if err != nil {
		return nil, err
	}
	if maxBytes < 0 {
		return nil, errors.New("download size limit must be nonnegative")
	}
	body, fallback, err := m.download(ctx, mautrix.ClientURLPath{"v1", "media", "download", uri.Homeserver, uri.FileID}, maxBytes)
	if fallback {
		body, _, err = m.download(ctx, mautrix.MediaURLPath{"v3", "download", uri.Homeserver, uri.FileID}, maxBytes)
	}
	return body, err
}

func (m *MediaClient) download(ctx context.Context, path mautrix.PrefixableURLPath, maxBytes int64) (io.ReadCloser, bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, m.Client.BuildURL(path), nil)
	if err != nil {
		return nil, false, err
	}
	if m.Client.AccessToken != "" {
		request.Header.Set("Authorization", "Bearer "+m.Client.AccessToken)
	}
	client := m.httpClient()
	// Redirects use presigned URLs. Cookies and credentials must stay on the homeserver.
	client.Jar = nil
	client.Timeout = transferTimeout(maxBytes)
	originTransport := client.Transport
	if originTransport == nil {
		originTransport = http.DefaultTransport
	}
	externalTransport := m.externalTransport
	if externalTransport == nil {
		externalTransport = netpolicy.NewTransport()
	}
	client.Transport = mediaTransport{origin: request.URL, trusted: originTransport, public: externalTransport}
	// The policy transport validates and pins DNS at dial time. Running
	// a second resolver before it could bypass the configured resolver.
	validate := m.ValidateURL
	if _, pinned := externalTransport.(*netpolicy.Transport); !pinned && validate == nil {
		validate = netpolicy.ValidateURL
	}
	redirected := false
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		redirected = true
		if len(via) >= 10 {
			return errors.New("too many Matrix media redirects")
		}
		next.Header.Del("Referer")
		previous := via[len(via)-1]
		if !sameOrigin(next.URL, previous.URL) || previous.Header.Get("Authorization") == "" {
			next.Header.Del("Authorization")
		}
		if next.URL.User != nil || (next.URL.Scheme != "https" && next.URL.Scheme != "http") {
			return errors.New("invalid Matrix media redirect URL")
		}
		if !sameOrigin(next.URL, request.URL) {
			if err := netpolicy.ValidateHTTPURL(next.URL); err != nil {
				return err
			}
			if validate != nil {
				if err := validate(next.Context(), next.URL); err != nil {
					return fmt.Errorf("validate Matrix media redirect: %w", err)
				}
			}
		}
		return nil
	}
	res, err := client.Do(request)
	if err != nil {
		return nil, false, fmt.Errorf("download Matrix media: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, 32<<10))
		if err != nil {
			return nil, false, fmt.Errorf("read Matrix media error (HTTP %d): %w", res.StatusCode, err)
		}
		var matrixErr *mautrix.RespError
		if code := new(mautrix.RespError); json.Unmarshal(data, code) == nil && code.ErrCode != "" {
			matrixErr = code
		}
		fallback := !redirected && endpointUnsupported(res, matrixErr)
		return nil, fallback, mautrix.HTTPError{Request: request, Response: res, ResponseBody: string(data), RespError: matrixErr}
	}
	if res.ContentLength > maxBytes {
		res.Body.Close()
		return nil, false, ErrDownloadTooLarge
	}
	if maxBytes == math.MaxInt64 {
		return res.Body, false, nil
	}
	return &boundedDownload{ReadCloser: res.Body, remaining: maxBytes}, false, nil
}

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

type boundedDownload struct {
	io.ReadCloser
	remaining int64
}

func (r *boundedDownload) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.remaining > 0 {
		n, err := r.ReadCloser.Read(p[:min(int64(len(p)), r.remaining)])
		r.remaining -= int64(n)
		return n, err
	}
	var extra [1]byte
	n, err := r.ReadCloser.Read(extra[:])
	if n != 0 {
		return 0, ErrDownloadTooLarge
	}
	return 0, err
}

type mediaTransport struct {
	origin          *url.URL
	trusted, public http.RoundTripper
}

func (t mediaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if sameOrigin(t.origin, req.URL) {
		return t.trusted.RoundTrip(req)
	}
	return t.public.RoundTrip(req)
}
