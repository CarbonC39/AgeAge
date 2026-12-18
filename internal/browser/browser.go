package browser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"time"

	"ageage/internal/policy"
	"ageage/internal/sandbox"
	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

type Config struct {
	Headless    bool
	BinaryPath  string
	Timeout     time.Duration
	IdleTTL     time.Duration
	ValidateURL func(context.Context, *url.URL) error
}

type Browser struct {
	config  Config
	gate    chan struct{}
	current *instance
	idle    *time.Timer
}

type instance struct {
	profile   string
	launcher  *launcher.Launcher
	socket    *cdp.WebSocket
	browser   *rod.Browser
	page      *rod.Page
	cancel    context.CancelFunc
	proxy     *http.Server
	transport *http.Transport
	exited    chan struct{}
}

func New(config Config) *Browser {
	if config.Timeout <= 0 {
		config.Timeout = 30 * time.Second
	}
	if config.IdleTTL <= 0 {
		config.IdleTTL = 5 * time.Minute
	}
	return &Browser{config: config, gate: make(chan struct{}, 1)}
}

func (b *Browser) use(ctx context.Context, navigate bool, run func(*rod.Page) (policy.ToolResult, error)) (policy.ToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, b.config.Timeout)
	defer cancel()
	select {
	case b.gate <- struct{}{}:
		defer func() { <-b.gate }()
	case <-ctx.Done():
		return policy.ToolResult{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return policy.ToolResult{}, err
	}
	if b.current == nil {
		if !navigate {
			return policy.ToolResult{}, policy.ErrorEnvelope{Category: policy.Conflict, Message: "Navigate before using the browser page."}
		}
		current, err := b.start(ctx)
		if err != nil {
			return policy.ToolResult{}, err
		}
		b.current = current
	}
	if b.idle != nil {
		b.idle.Stop()
	}
	defer b.armIdle()
	return run(b.current.page.Context(ctx))
}

func (b *Browser) armIdle() {
	var timer *time.Timer
	timer = time.AfterFunc(b.config.IdleTTL, func() {
		b.gate <- struct{}{}
		defer func() { <-b.gate }()
		if b.idle == timer {
			_ = b.closeLocked()
		}
	})
	b.idle = timer
}

func tempProfile() (string, error) {
	return os.MkdirTemp("", "ageage-chrome-*")
}

func (b *Browser) start(ctx context.Context) (current *instance, err error) {
	binary := b.config.BinaryPath
	if binary == "" {
		var found bool
		binary, found = launcher.LookPath()
		if !found {
			return nil, errors.New("Chrome or Chromium is unavailable")
		}
	}
	profile, err := tempProfile()
	if err != nil {
		return nil, err
	}
	life, cancel := context.WithCancel(context.Background())
	active := &instance{profile: profile, cancel: cancel}
	stopStartup := context.AfterFunc(ctx, cancel)
	defer stopStartup()
	defer func() {
		if err != nil {
			err = errors.Join(err, active.close())
		}
	}()
	// CDP handles page traffic. The local proxy blocks browser traffic that
	// bypasses page interception, including requests from newly opened tabs.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	active.proxy = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Browser request blocked", http.StatusForbidden)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = active.proxy.Serve(listener) }()
	defer func() {
		if err != nil {
			_ = listener.Close()
		}
	}()
	active.launcher = launcher.New().Context(ctx).Bin(binary).UserDataDir(profile).
		Headless(b.config.Headless).Env(sandbox.SafeEnv(nil, nil)...).
		Set("proxy-server", "http://"+listener.Addr().String()).
		Set("proxy-bypass-list", "<-loopback>").
		Set("disable-quic").
		Set("force-webrtc-ip-handling-policy", "disable_non_proxied_udp")
	endpoint, err := active.launcher.Launch()
	if err != nil {
		return nil, fmt.Errorf("launch browser: %w", err)
	}
	active.exited = make(chan struct{})
	go func() {
		active.launcher.Cleanup()
		close(active.exited)
	}()
	dialer := &startupDialer{}
	socket := &cdp.WebSocket{Dialer: dialer}
	if err := socket.Connect(ctx, endpoint, nil); err != nil {
		if dialer.conn != nil {
			_ = dialer.conn.Close()
		}
		return nil, err
	}
	active.socket = socket
	if err := dialer.conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	active.browser = rod.New().Context(life).Client(cdp.New().Start(socket))
	if err := active.browser.Connect(); err != nil {
		return nil, err
	}
	page, err := active.browser.Page(proto.TargetCreateTarget{})
	if err != nil {
		return nil, err
	}
	active.page = page.Context(life)
	active.transport = &http.Transport{
		DialContext:         dialPublic,
		MaxIdleConns:        20,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	client := &http.Client{Transport: boundedTransport{active.transport}, Timeout: b.config.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	router := active.page.HijackRequests()
	err = router.Add("*", "", func(request *rod.Hijack) {
		requestCtx, cancel := context.WithTimeout(request.Request.Req().Context(), b.config.Timeout)
		defer cancel()
		if err := b.validate(requestCtx, request.Request.URL()); err != nil {
			request.Response.Fail(proto.NetworkErrorReasonBlockedByClient)
			return
		}
		request.Request.SetContext(requestCtx)
		if request.Request.Body() == "" {
			request.Request.Req().Body = nil
		}
		if err := request.LoadResponse(client, true); err != nil {
			request.Response.Fail(proto.NetworkErrorReasonFailed)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("enable browser request interception: %w", err)
	}
	if !stopStartup() || ctx.Err() != nil {
		return nil, ctx.Err()
	}
	go router.Run()
	return active, nil
}

func (b *Browser) Close() error {
	b.gate <- struct{}{}
	defer func() { <-b.gate }()
	return b.closeLocked()
}

func (b *Browser) closeLocked() error {
	if b.idle != nil {
		b.idle.Stop()
		b.idle = nil
	}
	current := b.current
	b.current = nil
	if current == nil {
		return nil
	}
	return current.close()
}

func (i *instance) close() error {
	var err error
	if i.browser != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = i.browser.Context(ctx).Close()
		cancel()
	}
	i.cancel()
	if i.socket != nil {
		_ = i.socket.Close()
	}
	if i.transport != nil {
		i.transport.CloseIdleConnections()
	}
	if i.exited != nil {
		timer := time.NewTimer(time.Second)
		select {
		case <-i.exited:
			timer.Stop()
		case <-timer.C:
			i.launcher.Kill()
			select {
			case <-i.exited:
			case <-time.After(time.Second):
				err = errors.Join(err, errors.New("browser process did not exit"))
			}
		}
	}
	if i.proxy != nil {
		err = errors.Join(err, i.proxy.Close())
	}
	return errors.Join(err, os.RemoveAll(i.profile))
}

func parseURL(raw string) (*url.URL, error) {
	target, err := url.Parse(raw)
	if err != nil || !webURL(target) {
		return nil, errors.New("provide an absolute HTTP or HTTPS URL without credentials")
	}
	return target, nil
}

func webURL(target *url.URL) bool {
	return target != nil && (target.Scheme == "http" || target.Scheme == "https") && target.Hostname() != "" && target.User == nil && target.Opaque == ""
}

func (b *Browser) validate(ctx context.Context, target *url.URL) error {
	if !webURL(target) {
		return errors.New("only HTTP and HTTPS URLs without credentials are allowed")
	}
	if b.config.ValidateURL != nil {
		if err := b.config.ValidateURL(ctx, target); err != nil {
			return err
		}
	}
	_, err := publicAddresses(ctx, target.Hostname())
	return err
}

var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
}

func publicAddresses(ctx context.Context, host string) ([]netip.Addr, error) {
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	if len(addresses) == 0 {
		return nil, errors.New("browser host has no IP address")
	}
	for _, address := range addresses {
		address = address.Unmap()
		if !address.IsGlobalUnicast() || address.IsPrivate() || address.Zone() != "" {
			return nil, errors.New("browser host resolves to a non-public address")
		}
		for _, network := range specialNetworks {
			if network.Contains(address) {
				return nil, errors.New("browser host resolves to a special-use address")
			}
		}
	}
	return addresses, nil
}

func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := publicAddresses(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	var failures error
	for _, address := range addresses {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(address.String(), port))
		if err == nil {
			return conn, nil
		}
		failures = errors.Join(failures, err)
	}
	return nil, failures
}

type boundedTransport struct{ transport *http.Transport }

func (t boundedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	response.Body = http.MaxBytesReader(nil, response.Body, 16<<20)
	return response, nil
}

type startupDialer struct{ conn net.Conn }

func (d *startupDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	d.conn = conn
	return conn, nil
}
