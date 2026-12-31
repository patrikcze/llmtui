package web

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBlockedIPSeesEmbeddedIPv4(t *testing.T) {
	for _, s := range []string{
		"::ffff:10.0.0.1", "::ffff:100.64.0.1", "::10.0.0.1", "::ffff:0:10.0.0.1",
		"64:ff9b::a9fe:a9fe", "64:ff9b::7f00:1", "64:ff9b:1::808:808",
		"2002:7f00:1::", "2002:808:808::1", "2001:0:808:808::1", "0.1.2.3",
	} {
		if !blockedIP(net.ParseIP(s)) {
			t.Errorf("%s is allowed", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "::ffff:8.8.8.8", "64:ff9b::808:808", "2606:4700::1111", "2001:4860:4860::8888"} {
		if blockedIP(net.ParseIP(s)) {
			t.Errorf("%s is blocked", s)
		}
	}
}

func TestDialTriesVettedAddresses(t *testing.T) {
	refused := errors.New("refused")
	addrs := func(list ...string) (out []net.IPAddr) {
		for _, s := range list {
			out = append(out, net.IPAddr{IP: net.ParseIP(s)})
		}
		return out
	}
	tests := []struct {
		name   string
		addrs  []net.IPAddr
		up     string
		dialed []string
		want   error
	}{
		{"the second answers", addrs("192.0.2.1", "10.0.0.1", "192.0.2.2", "192.0.2.3"), "192.0.2.2:443", []string{"192.0.2.1:443", "192.0.2.2:443"}, nil},
		{"none answers", addrs("192.0.2.1", "192.0.2.2"), "", []string{"192.0.2.1:443", "192.0.2.2:443"}, refused},
		{"all blocked", addrs("10.0.0.1", "127.0.0.1"), "10.0.0.1:443", nil, errBlockedAddress},
		{"no address", nil, "", nil, errBlockedAddress},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dialed []string
			conn, err := new(Client).dialVetted(t.Context(), "example.test", "443", tt.addrs, time.Minute, func(_ context.Context, addr string) (net.Conn, error) {
				dialed = append(dialed, addr)
				if addr != tt.up {
					return nil, refused
				}
				c, _ := net.Pipe()
				return c, nil
			})
			if !errors.Is(err, tt.want) || (conn != nil) != (tt.want == nil) || !slices.Equal(dialed, tt.dialed) {
				t.Fatalf("conn %v, err %v, dialed %v", conn, err, dialed)
			}
		})
	}

	t.Run("one deadline", func(t *testing.T) {
		var dialed []string
		hang := func(ctx context.Context, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			if !strings.HasPrefix(addr, "192.0.2.3") {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			c, _ := net.Pipe()
			return c, nil
		}
		list := addrs("192.0.2.1", "192.0.2.2", "192.0.2.3")
		if conn, err := new(Client).dialVetted(t.Context(), "example.test", "443", list, 300*time.Millisecond, hang); err != nil || conn == nil {
			t.Fatalf("silent addresses used up the time: %v after %v", err, dialed)
		}
		dialed = nil
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(20*time.Millisecond, cancel)
		if _, err := new(Client).dialVetted(ctx, "example.test", "443", list, time.Minute, hang); !errors.Is(err, context.Canceled) || len(dialed) != 1 {
			t.Fatalf("after cancelling: %v, dialed %v", err, dialed)
		}
	})
}
