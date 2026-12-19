package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"os"
	"sync"
	"time"

	"ageage/internal/netpolicy"
	"golang.org/x/net/netutil"
)

const (
	proxyConnections = 16
	proxyTimeout     = 10 * time.Minute
)

// startProxy exposes only a private Unix socket. The sandbox has its own
// network namespace and no route to host interfaces.
func startProxy(ctx context.Context, socketPath string) (func(), error) {
	return serveProxy(ctx, socketPath, &netpolicy.NetworkPolicy{Dial: dialOffHost})
}

// NetworkPolicy resolves the destination once, rejects non-public answers,
// and calls this hook with a numeric address. A public IP may still be local.
func dialOffHost(ctx context.Context, network, address string) (net.Conn, error) {
	target, err := netip.ParseAddrPort(address)
	if err != nil || network != "tcp" || (target.Port() != 80 && target.Port() != 443) {
		return nil, netpolicy.ErrBlocked
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("inspect host interfaces: %w", err)
	}
	if err := rejectHostAddress(target.Addr(), addrs); err != nil {
		return nil, err
	}
	return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, target.String())
}

func rejectHostAddress(target netip.Addr, addrs []net.Addr) error {
	for _, addr := range addrs {
		ip, _, err := net.ParseCIDR(addr.String())
		if err != nil {
			return fmt.Errorf("inspect host address: %w", err)
		}
		if ip.Equal(net.IP(target.AsSlice())) {
			return netpolicy.ErrBlocked
		}
	}
	return nil
}

func serveProxy(parent context.Context, socketPath string, policy *netpolicy.NetworkPolicy) (func(), error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen on sandbox proxy socket: %w", err)
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		listener.Close()
		return nil, fmt.Errorf("restrict sandbox proxy socket: %w", err)
	}
	ctx, cancel := context.WithCancel(parent)
	// Transport can continue a dial after a client disconnects. Bound those
	// dials as well as accepted sockets, and cancel them at sandbox teardown.
	dials := make(chan struct{}, proxyConnections)
	dial := func(request context.Context, network, address string) (net.Conn, error) {
		select {
		case dials <- struct{}{}:
			defer func() { <-dials }()
		default:
			return nil, errors.New("proxy connection limit reached")
		}
		dialCtx, done := context.WithTimeout(request, 15*time.Second)
		defer done()
		stop := context.AfterFunc(ctx, done)
		defer stop()
		return policy.DialContext(dialCtx, network, address)
	}
	transport := &http.Transport{
		DialContext: dial, DisableKeepAlives: true, DisableCompression: true,
		ResponseHeaderTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10,
	}
	forward := &httputil.ReverseProxy{
		Transport:    transport,
		Rewrite:      func(p *httputil.ProxyRequest) { p.Out.Host = p.Out.URL.Host },
		ErrorHandler: proxyError,
	}
	server := &http.Server{
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: proxyTimeout, WriteTimeout: proxyTimeout,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := *r.URL
			if r.Method == http.MethodConnect {
				if u.Host != r.RequestURI || u.Port() != "443" {
					proxyError(w, r, netpolicy.ErrBlocked)
					return
				}
				u.Scheme = "https"
			} else if u.Scheme != "http" || (u.Port() != "" && u.Port() != "80") || r.Header.Get("Upgrade") != "" {
				proxyError(w, r, netpolicy.ErrBlocked)
				return
			}
			if err := policy.ValidateDestination(&u); err != nil {
				proxyError(w, r, err)
				return
			}
			reqCtx, done := context.WithTimeout(r.Context(), proxyTimeout)
			defer done()
			if r.Method != http.MethodConnect {
				forward.ServeHTTP(w, r.WithContext(reqCtx))
				return
			}
			upstream, err := dial(reqCtx, "tcp", u.Host)
			if err != nil {
				proxyError(w, r, err)
				return
			}
			tunnel(reqCtx, w, upstream)
		}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		if err := server.Serve(netutil.LimitListener(listener, proxyConnections)); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "sandbox proxy stopped: %v\n", err)
		}
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		server.Close()
		<-done
	})
	unschedule := context.AfterFunc(parent, stop)
	return func() { unschedule(); stop() }, nil
}

func proxyError(w http.ResponseWriter, _ *http.Request, err error) {
	if errors.Is(err, netpolicy.ErrBlocked) {
		http.Error(w, "Only public HTTP on port 80 and CONNECT on port 443 are allowed.", http.StatusForbidden)
	} else if errors.Is(err, context.DeadlineExceeded) {
		http.Error(w, "Proxy request timed out.", http.StatusGatewayTimeout)
	} else {
		// Never disclose internal DNS answers or interface addresses.
		http.Error(w, "Proxy could not reach the upstream server.", http.StatusBadGateway)
	}
}

func tunnel(ctx context.Context, w http.ResponseWriter, upstream net.Conn) {
	defer upstream.Close()
	client, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "Cannot establish proxy tunnel.", http.StatusBadGateway)
		return
	}
	defer client.Close()
	// Server.Close does not manage hijacked connections. Closing both ends
	// unblocks both copies even when neither peer sends another byte.
	closeBoth := func() { client.Close(); upstream.Close() }
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(upstream, rw.Reader) // Include bytes buffered after CONNECT.
		closeBoth()
	}()
	io.Copy(client, upstream)
	closeBoth()
	<-done
}
