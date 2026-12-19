package matrix

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"

	"ageage/internal/netpolicy"
)

type mediaResolver func(context.Context, string, string) ([]netip.Addr, error)

func (r mediaResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return r(ctx, network, host)
}

func TestMediaCrossOriginUsesPinnedTransport(t *testing.T) {
	var originRequests, lookups, dials atomic.Int32
	media := mediaForTest(t, func(w http.ResponseWriter, r *http.Request) {
		originRequests.Add(1)
		if r.URL.Host != "matrix.example.org" {
			t.Errorf("homeserver transport received external URL %s", r.URL)
		}
		http.Redirect(w, r, "https://external.example/file", http.StatusFound)
	})
	dialErr := errors.New("test dial")
	network := &netpolicy.NetworkPolicy{
		Resolver: mediaResolver(func(_ context.Context, _, host string) ([]netip.Addr, error) {
			if host != "external.example" {
				t.Errorf("resolved unexpected host %q", host)
			}
			if lookups.Add(1) != 1 {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("::ffff:8.8.8.8")}, nil
		}),
		Dial: func(_ context.Context, _, address string) (net.Conn, error) {
			dials.Add(1)
			if address != "8.8.8.8:443" {
				t.Errorf("dialed %q", address)
			}
			return nil, dialErr
		},
	}
	media.externalTransport = network.NewTransport()
	defer network.CloseIdleConnections()
	_, err := media.Download(t.Context(), "mxc://example.org/sample", 100)
	if !errors.Is(err, dialErr) || originRequests.Load() != 1 || lookups.Load() != 1 || dials.Load() != 1 {
		t.Fatalf("download = %v, origin requests = %d, lookups = %d, dials = %d", err, originRequests.Load(), lookups.Load(), dials.Load())
	}
}

func TestMediaRejectsPrivateCrossOriginRedirect(t *testing.T) {
	media := mediaForTest(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1/file", http.StatusFound)
	})
	_, err := media.Download(t.Context(), "mxc://example.org/sample", 100)
	if !errors.Is(err, netpolicy.ErrBlocked) {
		t.Fatalf("download error = %v", err)
	}
}
