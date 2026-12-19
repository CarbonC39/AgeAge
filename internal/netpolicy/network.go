// Package netpolicy restricts outbound HTTP requests to verified public destinations.
package netpolicy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type ipResolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

// NetworkPolicy validates HTTP destinations and owns a reusable transport.
// Its zero value is ready for use.
type NetworkPolicy struct {
	allowedDomains, blockedDomains []string
	// Resolver and Dial optionally override DNS resolution and socket creation.
	// Set them before first use. Dial receives a validated numeric address.
	Resolver  ipResolver
	Dial      func(context.Context, string, string) (net.Conn, error)
	once      sync.Once
	transport *Transport
}

func NewNetworkPolicy(allowed, blocked []string) *NetworkPolicy {
	return &NetworkPolicy{allowedDomains: slices.Clone(allowed), blockedDomains: slices.Clone(blocked)}
}

type Transport struct {
	base   *http.Transport
	policy *NetworkPolicy
}

func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.policy.ValidateDestination(req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.base.RoundTrip(req)
}

func (t *Transport) CloseIdleConnections() { t.base.CloseIdleConnections() }

var publicNetwork NetworkPolicy

var blockedNetworks = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("::ffff:0:0:0/96"),
	netip.MustParsePrefix("fec0::/10"),
}

var ErrBlocked = errors.New("destination blocked by the network policy")

func blockedIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return true
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return true
	}
	for _, prefix := range blockedNetworks {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func (p *NetworkPolicy) resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	var addresses []netip.Addr
	if addr, err := netip.ParseAddr(host); err == nil {
		addresses = []netip.Addr{addr}
	} else {
		resolver := p.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		addresses, err = resolver.LookupNetIP(lookupCtx, "ip", host)
		if err != nil {
			return nil, err
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("DNS returned no addresses for %q", host)
	}
	for _, addr := range addresses {
		if blockedIP(addr) {
			return nil, fmt.Errorf("%w: %s resolves to %s", ErrBlocked, host, addr)
		}
	}
	return addresses, nil
}

func ValidateHTTPURL(raw *url.URL) error {
	if raw == nil || (raw.Scheme != "http" && raw.Scheme != "https") || raw.Hostname() == "" || raw.Opaque != "" {
		return fmt.Errorf("%w: an absolute HTTP or HTTPS URL is required", ErrBlocked)
	}
	if raw.User != nil || strings.Contains(raw.Host, "%") {
		return fmt.Errorf("%w: URL credentials and IPv6 zone identifiers are forbidden", ErrBlocked)
	}
	return nil
}

func (p *NetworkPolicy) ValidateURL(ctx context.Context, raw *url.URL) error {
	if err := p.ValidateDestination(raw); err != nil {
		return err
	}
	_, err := p.resolve(ctx, raw.Hostname())
	return err
}

func ValidateURL(ctx context.Context, raw *url.URL) error {
	return publicNetwork.ValidateURL(ctx, raw)
}

func (p *NetworkPolicy) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := p.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	dial := p.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	var failure error
	for _, addr := range addresses {
		conn, err := dial(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		failure = errors.Join(failure, err)
	}
	return nil, failure
}

func (p *NetworkPolicy) NewTransport() *Transport {
	p.once.Do(func() {
		p.transport = &Transport{policy: p, base: &http.Transport{
			DialContext:            p.DialContext,
			ForceAttemptHTTP2:      true,
			MaxIdleConns:           100,
			IdleConnTimeout:        90 * time.Second,
			TLSHandshakeTimeout:    10 * time.Second,
			ExpectContinueTimeout:  time.Second,
			MaxResponseHeaderBytes: 1 << 20,
		}}
	})
	return p.transport
}

func (p *NetworkPolicy) CloseIdleConnections() { p.NewTransport().CloseIdleConnections() }

func NewTransport() *Transport { return publicNetwork.NewTransport() }

func (p *NetworkPolicy) NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: p.NewTransport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > 10 {
				return errors.New("stopped after 10 redirects")
			}
			if err := p.ValidateDestination(req.URL); err != nil {
				return err
			}
			first := via[0].URL
			if !strings.EqualFold(first.Host, req.URL.Host) || first.Scheme != req.URL.Scheme {
				req.Header.Del("X-Subscription-Token")
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

func NewHTTPClient(timeout time.Duration) *http.Client {
	return publicNetwork.NewHTTPClient(timeout)
}

func (p *NetworkPolicy) ValidateDestination(raw *url.URL) error {
	if err := ValidateHTTPURL(raw); err != nil {
		return err
	}
	if ip, err := netip.ParseAddr(raw.Hostname()); err == nil && blockedIP(ip) {
		return ErrBlocked
	}
	host := strings.TrimSuffix(strings.ToLower(raw.Hostname()), ".")
	matches := func(domain string) bool {
		domain = strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(domain), "*."), ".")
		return domain != "" && (host == domain || strings.HasSuffix(host, "."+domain))
	}
	if slices.ContainsFunc(p.blockedDomains, matches) || (len(p.allowedDomains) > 0 && !slices.ContainsFunc(p.allowedDomains, matches)) {
		return fmt.Errorf("%w: hostname is outside the configured domains", ErrBlocked)
	}
	return nil
}
