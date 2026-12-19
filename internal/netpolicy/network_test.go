package netpolicy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
)

type testResolver []netip.Addr

func (r testResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return r, nil
}

func TestDialRejectsZoneBeforeUnmapping(t *testing.T) {
	ip := netip.MustParseAddr("::ffff:8.8.8.8%test")
	network := NetworkPolicy{
		Resolver: testResolver{ip},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			t.Error("dial received a zoned DNS answer")
			return nil, errors.New("unexpected dial")
		},
	}
	if _, err := network.DialContext(t.Context(), "tcp", "example.org:80"); !errors.Is(err, ErrBlocked) {
		t.Fatalf("zoned address error = %v", err)
	}
}
