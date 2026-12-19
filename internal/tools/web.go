package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"ageage/internal/netpolicy"
	"ageage/internal/policy"
	"ageage/internal/store"

	"codeberg.org/readeck/go-readability/v2"
	markdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/andybalholm/cascadia"
	"golang.org/x/net/html"
)

type WebFetchOptions struct {
	Network        *NetworkPolicy
	Store          *store.Store
	Timeout        time.Duration
	MaxBinaryBytes int64
}

type webFetchArgs struct {
	URL            string `json:"url"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func NewWebFetch(options WebFetchOptions) policy.Tool {
	network := options.Network
	if network == nil {
		network = &publicNetwork
	}
	timeout := defaultDuration(options.Timeout, 20*time.Second)
	client := network.NewHTTPClient(0)
	meta := readMeta("web_fetch")
	meta.Network = true
	return tool[webFetchArgs]{meta, "Fetch an HTTP URL and return readable text or a staged attachment.",
		object(schema{"url": described("HTTP or HTTPS URL to fetch.", nonempty()), "timeout_seconds": described("Maximum time to wait, in seconds.", integer(1, 60))}, "url"),
		func(ctx context.Context, args webFetchArgs) (policy.ToolResult, error) {
			ctx, cancel := context.WithTimeout(ctx, seconds(args.TimeoutSeconds, timeout))
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, args.URL, nil)
			if err != nil {
				return policy.ToolResult{}, fail(policy.InvalidArgs, "Invalid fetch URL.")
			}
			response, err := doWebRequest(network, client, request)
			if err != nil {
				return policy.ToolResult{}, err
			}
			defer response.Body.Close()
			header := responseHeader(response)
			reader := bufio.NewReader(response.Body)
			if err := responseError(response, reader); err != nil {
				return policy.ToolResult{Text: header}, err
			}
			contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
			if contentType == "" {
				sample, err := reader.Peek(512)
				if err != nil && !errors.Is(err, io.EOF) {
					return policy.ToolResult{Text: header}, err
				}
				contentType, _, _ = mime.ParseMediaType(http.DetectContentType(sample))
			}
			if !textMediaType(contentType) {
				result, err := stageResponse(ctx, options, response, reader, contentType)
				result.Text = header + result.Text
				return result, err
			}
			body, err := readBounded(reader, commandCaptureLimit)
			if err != nil {
				return policy.ToolResult{Text: header}, err
			}
			text := string(body)
			if contentType == "text/html" || contentType == "application/xhtml+xml" {
				article, extractErr := readability.FromReader(bytes.NewReader(body), response.Request.URL)
				text, err = convertHTML(body, article.Node, extractErr)
				if err != nil {
					return policy.ToolResult{Text: header}, err
				}
			}
			return policy.ToolResult{Text: header + text}, nil
		}}
}

func convertHTML(body []byte, article *html.Node, extractErr error) (string, error) {
	var text, notice string
	var err error
	if extractErr != nil || article == nil {
		if extractErr == nil {
			extractErr = errors.New("no readable article found")
		}
		notice = fmt.Sprintf("Article extraction failed (%v). Using the full HTML page.\n", extractErr)
		text, err = markdown.ConvertString(string(body))
	} else {
		var converted []byte
		converted, err = markdown.ConvertNode(article)
		text = string(converted)
	}
	if err == nil && strings.TrimSpace(text) == "" {
		err = errors.New("no readable text in the converted document")
	}
	if err != nil {
		return "", &policy.ErrorEnvelope{
			Category: "upstream_error",
			Message:  notice + "HTML to Markdown conversion failed: " + err.Error(),
			Hint:     "Try a text version of the page or another source.",
		}
	}
	return notice + text, nil
}

func textMediaType(contentType string) bool {
	return strings.HasPrefix(contentType, "text/") || strings.HasSuffix(contentType, "+json") ||
		strings.HasSuffix(contentType, "+xml") || contentType == "application/json" ||
		contentType == "application/xml" || contentType == "application/markdown"
}

func stageResponse(ctx context.Context, options WebFetchOptions, response *http.Response, reader io.Reader, contentType string) (policy.ToolResult, error) {
	session := ScopeFromContext(ctx).SessionID
	if options.Store == nil || session == "" {
		return policy.ToolResult{}, fail(policy.PermissionDenied, "Binary downloads require an active session and staging store.")
	}
	name := path.Base(response.Request.URL.Path)
	_, params, _ := mime.ParseMediaType(response.Header.Get("Content-Disposition"))
	if filename := params["filename"]; filename != "" {
		name = path.Base(strings.ReplaceAll(filename, "\\", "/"))
	}
	if name == "." || name == ".." || name == "/" || name == "" || strings.ContainsAny(name, "\x00\r\n\\") {
		name = "download"
	}
	limit := options.MaxBinaryBytes
	if limit <= 0 {
		limit = 32 << 20
	}
	if response.ContentLength > limit {
		return policy.ToolResult{}, fail("limit_exceeded", fmt.Sprintf("Download exceeds the %d-byte staging limit.", limit))
	}
	file, err := options.Store.StageStream(ctx, session, "tool_output", name, contentType, reader, limit)
	if err != nil {
		return policy.ToolResult{}, err
	}
	ref := attachmentPrefix + file.Ref
	return policy.ToolResult{Text: fmt.Sprintf("Staged %q (%d bytes) as %s", file.Filename, file.Bytes, ref), Resources: []string{ref}}, nil
}

func doWebRequest(network *NetworkPolicy, client *http.Client, request *http.Request) (*http.Response, error) {
	if err := network.ValidateDestination(request.URL); err != nil {
		return nil, webTransportError(err)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, webTransportError(err)
	}
	return response, nil
}

func webTransportError(err error) error {
	switch {
	case errors.Is(err, netpolicy.ErrBlocked):
		return &policy.ErrorEnvelope{
			Category: policy.NetworkBlocked, Message: err.Error(),
			Hint: "Use a public HTTP or HTTPS URL whose redirects also resolve to public addresses.",
		}
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	default:
		return retry("network_error", err.Error())
	}
}

func responseHeader(response *http.Response) string {
	return fmt.Sprintf("Final URL: %s\nHTTP status: %d\nContent-Type: %s\n\n",
		response.Request.URL, response.StatusCode, response.Header.Get("Content-Type"))
}

func responseError(response *http.Response, reader *bufio.Reader) error {
	status := response.StatusCode
	header := strings.TrimSpace(responseHeader(response))
	switch status {
	case http.StatusTooManyRequests:
		hint := "Wait before trying again."
		if after := response.Header.Get("Retry-After"); after != "" {
			hint = fmt.Sprintf("Retry after the interval or date supplied by the server (Retry-After: %s).", after)
		}
		return &policy.ErrorEnvelope{Category: policy.RateLimited, Retryable: true, Message: header, Hint: hint}
	case http.StatusForbidden:
		hint := "Check that the URL is publicly accessible and permits automated requests."
		if challengePage(response, reader) {
			hint = "The site presented a web application firewall or bot challenge. Use an official API or another public source."
		}
		return &policy.ErrorEnvelope{Category: "upstream_error", Message: header, Hint: hint}
	}
	if challengePage(response, reader) {
		return &policy.ErrorEnvelope{Category: "upstream_error", Message: header,
			Hint: "The server returned a bot challenge. Use an official API or another public source."}
	}
	if status < 200 || status >= 300 {
		return &policy.ErrorEnvelope{Category: "upstream_error", Retryable: status >= 500, Message: header}
	}
	return nil
}

func challengePage(response *http.Response, reader *bufio.Reader) bool {
	if response.Header.Get("CF-Mitigated") == "challenge" {
		return true
	}
	if !strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "html") {
		return false
	}
	sample, _ := reader.Peek(4096)
	lower := strings.ToLower(string(sample))
	return (response.StatusCode != http.StatusOK && (strings.Contains(lower, "/cdn-cgi/challenge-platform") || strings.Contains(lower, "cf-chl-"))) ||
		strings.Contains(lower, "<title>just a moment")
}

type WebSearchOptions struct {
	Network    *NetworkPolicy
	Provider   string
	Endpoint   string
	APIKey     string
	Timeout    time.Duration
	Logger     *slog.Logger
	MaxResults int
}

type webSearchArgs struct {
	Credential string `json:"credential"`
	Query      string `json:"query"`
	MaxResults int    `json:"max_results"`
	Count      int    `json:"count"`
}

type searchResult struct {
	Title, URL, Snippet string
}

func NewWebSearch(options WebSearchOptions) policy.Tool {
	if options.Network == nil {
		options.Network = &publicNetwork
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	options.Provider = strings.ToLower(options.Provider)
	if options.Provider == "" {
		options.Provider = "duckduckgo"
	}
	client := options.Network.NewHTTPClient(defaultDuration(options.Timeout, 20*time.Second))
	meta := readMeta("web_search")
	meta.Network = true
	properties := schema{
		"query":       described("Search terms.", nonempty()),
		"max_results": described("Maximum number of search results.", integer(1, 20)),
		"count":       described("Number of search results to return.", integer(1, 20)),
	}
	vaultClient := *client
	if options.Provider == "brave" || options.Provider == "tavily" {
		properties["credential"] = described("Optional vault reference {{cred:name}}. Never supply a secret.", schema{"type": "string", "minLength": 1, "pattern": policy.CredentialPattern})
		vaultClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return classifiedTool[webSearchArgs]{tool: tool[webSearchArgs]{meta, "Search the web using the configured provider.",
		object(properties, "query"),
		func(ctx context.Context, args webSearchArgs) (policy.ToolResult, error) {
			limit := args.Count
			if limit == 0 {
				limit = args.MaxResults
			}
			maximum := options.MaxResults
			if maximum <= 0 {
				maximum = 20
			}
			if limit == 0 {
				limit = 5
			}
			limit = min(limit, maximum)
			requestOptions, requestClient := options, client
			// The dispatcher resolves authorized references after classification.
			if args.Credential != "" {
				requestOptions.APIKey = args.Credential
				requestClient = &vaultClient
			}
			request, err := requestOptions.searchRequest(ctx, args.Query, limit)
			if err != nil {
				return policy.ToolResult{}, err
			}
			options.Logger.DebugContext(ctx, "Web search requested", "provider", options.Provider)
			response, err := doWebRequest(options.Network, requestClient, request)
			if err != nil {
				return policy.ToolResult{}, err
			}
			defer response.Body.Close()
			reader := bufio.NewReader(response.Body)
			if err := responseError(response, reader); err != nil {
				options.Logger.DebugContext(ctx, "Web search rejected", "provider", options.Provider, "status", response.StatusCode)
				return policy.ToolResult{}, err
			}
			body, err := readBounded(reader, commandCaptureLimit)
			if err != nil {
				return policy.ToolResult{}, err
			}
			results, err := parseSearch(options.Provider, body)
			if err != nil {
				return policy.ToolResult{}, fail("upstream_error", fmt.Sprintf("Could not parse %s search results: %v", options.Provider, err))
			}
			var text strings.Builder
			count, invalid := 0, 0
			for _, result := range results {
				u, err := url.Parse(result.URL)
				if err != nil || netpolicy.ValidateHTTPURL(u) != nil {
					invalid++
					continue
				}
				count++
				fmt.Fprintf(&text, "%d. %s\n%s\n%s\n\n", count, result.Title, u, result.Snippet)
				if count == limit {
					break
				}
			}
			if invalid != 0 {
				notice := fmt.Sprintf("Skipped %d %s search results with invalid URLs.", invalid, options.Provider)
				if count == 0 {
					return policy.ToolResult{}, fail("upstream_error", notice)
				}
				text.WriteString(notice)
			}
			if count == 0 {
				return policy.ToolResult{Text: "No search results."}, nil
			}
			return policy.ToolResult{Text: strings.TrimSpace(text.String())}, nil
		}}, classify: func(args webSearchArgs) (policy.ActionInfo, error) {
		if args.Credential != "" && !policy.IsCredentialReference(args.Credential) {
			return policy.ActionInfo{}, fail(policy.InvalidArgs, "Use a vault reference {{cred:name}} for the search credential.")
		}
		target := options
		target.APIKey = "classification"
		req, err := target.searchRequest(context.Background(), args.Query, 1)
		if err != nil {
			return policy.ActionInfo{}, err
		}
		return action(meta, "search", req.URL.Scheme+"://"+req.URL.Host, "Search "+req.URL.Hostname()), nil
	}}
}

func (o WebSearchOptions) searchRequest(ctx context.Context, query string, count int) (*http.Request, error) {
	endpoint, method := o.Endpoint, http.MethodGet
	var payload io.Reader
	switch o.Provider {
	case "duckduckgo":
		if endpoint == "" {
			endpoint = "https://html.duckduckgo.com/html/"
		}
	case "searxng":
		if endpoint == "" {
			return nil, fail(policy.InvalidArgs, "Configure a SearXNG search endpoint.")
		}
	case "tavily":
		if endpoint == "" {
			endpoint = "https://api.tavily.com/search"
		}
		method = http.MethodPost
		body, err := json.Marshal(map[string]any{"query": query, "max_results": count})
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(body)
	case "brave":
		if endpoint == "" {
			endpoint = "https://api.search.brave.com/res/v1/web/search"
		}
	default:
		return nil, fail(policy.InvalidArgs, "Unknown web search provider.")
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, payload)
	if err != nil {
		return nil, fail(policy.InvalidArgs, "Invalid web search endpoint.")
	}
	if (o.Provider == "brave" || o.Provider == "tavily") && o.APIKey == "" {
		return nil, fail(policy.PermissionDenied, "Configure an API key for the search provider.")
	}
	values := req.URL.Query()
	if method == http.MethodGet {
		values.Set("q", query)
	}
	switch o.Provider {
	case "brave":
		values.Set("count", strconv.Itoa(count))
		req.Header.Set("X-Subscription-Token", o.APIKey)
	case "searxng":
		values.Set("format", "json")
	case "tavily":
		req.Header.Set("Authorization", "Bearer "+o.APIKey)
		req.Header.Set("Content-Type", "application/json")
	}
	req.URL.RawQuery = values.Encode()
	if o.Provider != "duckduckgo" {
		req.Header.Set("Accept", "application/json")
	}
	return req, nil
}

func parseSearch(provider string, body []byte) ([]searchResult, error) {
	if provider == "duckduckgo" {
		return parseDuckDuckGo(body)
	}
	type item struct{ Title, URL, Description, Content string }
	var response struct {
		Results []item
		Web     struct{ Results []item }
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	if provider == "brave" {
		response.Results = response.Web.Results
	}
	if response.Results == nil {
		return nil, errors.New("missing results array")
	}
	results := make([]searchResult, 0, len(response.Results))
	for _, result := range response.Results {
		snippet := result.Content
		if snippet == "" {
			snippet = result.Description
		}
		results = append(results, searchResult{result.Title, result.URL, snippet})
	}
	return results, nil
}

var duckSelectors = [...]cascadia.Selector{
	cascadia.MustCompile(".result"), cascadia.MustCompile(".result__a"), cascadia.MustCompile(".result__snippet"),
}

func parseDuckDuckGo(body []byte) ([]searchResult, error) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	var results []searchResult
	for _, row := range duckSelectors[0].MatchAll(doc) {
		link := duckSelectors[1].MatchFirst(row)
		if link == nil {
			continue
		}
		for _, attr := range link.Attr {
			if attr.Key != "href" {
				continue
			}
			u, err := url.Parse(attr.Val)
			if err != nil {
				continue
			}
			href := u.String()
			if destination := u.Query().Get("uddg"); destination != "" {
				href = destination
			}
			results = append(results, searchResult{nodeText(link), href, nodeText(duckSelectors[2].MatchFirst(row))})
		}
	}
	return results, nil
}

func nodeText(node *html.Node) string {
	if node == nil {
		return ""
	}
	var text strings.Builder
	for child := range node.Descendants() {
		if child.Type == html.TextNode {
			text.WriteString(child.Data)
		}
	}
	return strings.Join(strings.Fields(text.String()), " ")
}
