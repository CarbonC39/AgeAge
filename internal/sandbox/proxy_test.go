package sandbox

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"ageage/internal/netpolicy"
)

type proxyDNS struct{}

func (proxyDNS) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
}

func TestProxy(t *testing.T) {
	ip := netip.MustParseAddr("8.8.8.8")
	if !errors.Is(rejectHostAddress(ip, []net.Addr{&net.IPNet{IP: ip.AsSlice(), Mask: net.CIDRMask(24, 32)}}), netpolicy.ErrBlocked) {
		t.Fatal("allowed public host interface address")
	}
	socket := filepath.Join(t.TempDir(), "proxy")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &netpolicy.NetworkPolicy{Resolver: proxyDNS{}, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			switch address {
			case "8.8.8.8:80":
				req, err := http.ReadRequest(bufio.NewReader(peer))
				if err != nil || req.Header.Get("Proxy-Authorization") != "" {
					t.Errorf("upstream request: %v, %v", req, err)
					return
				}
				io.WriteString(peer, "HTTP/1.1 204 No Content\r\n\r\n")
			case "8.8.8.8:443":
				io.Copy(peer, peer)
			default:
				t.Errorf("unexpected dial %s", address)
			}
		}()
		return client, nil
	}}
	stop, err := serveProxy(ctx, socket, p)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	call := func(line, data string, code int) *bufio.Reader {
		t.Helper()
		c, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(3 * time.Second))
		io.WriteString(c, line+" HTTP/1.1\r\nHost: example.org\r\nProxy-Authorization: secret\r\n\r\n"+data)
		reader := bufio.NewReader(c)
		resp, err := http.ReadResponse(reader, nil)
		if err != nil || resp.StatusCode != code {
			t.Fatalf("%s: %v, %v", line, resp, err)
		}
		return reader
	}
	for _, request := range []string{"GET http://127.0.0.1/", "GET http://example.org:9090/", "CONNECT [::1]:443", "CONNECT example.org:80", "CONNECT 10.0.0.1:443"} {
		call(request, "", 403)
	}
	call("GET http://example.org/path", "", 204)
	reader := call("CONNECT example.org:443", "hello\n", 200)
	if line, err := reader.ReadString('\n'); line != "hello\n" || err != nil {
		t.Fatalf("tunnel: %q, %v", line, err)
	}
	cancel()
	stop()
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("tunnel shutdown: %v", err)
	}
}
