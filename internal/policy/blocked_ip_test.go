package policy

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestIsBlockedIP(t *testing.T) {
	tests := []struct {
		address string
		blocked bool
	}{
		{"0.1.2.3", true}, {"10.0.0.1", true}, {"100.64.0.1", true},
		{"127.0.0.1", true}, {"169.254.169.254", true}, {"172.16.0.1", true},
		{"192.0.0.1", true}, {"192.0.2.1", true}, {"192.88.99.1", true},
		{"192.168.0.1", true}, {"198.18.0.1", true}, {"198.19.255.255", true},
		{"198.51.100.1", true}, {"203.0.113.1", true}, {"224.0.0.1", true},
		{"240.0.0.1", true}, {"255.255.255.255", true},
		{"::", true}, {"::1", true}, {"::ffff:127.0.0.1", true},
		{"64:ff9b::a9fe:a9fe", true}, {"64:ff9b:1::1", true}, {"100::1", true},
		{"2001::1", true}, {"2001:db8::1", true}, {"2002:c0a8:0101::1", true},
		{"fd00::1", true}, {"fe80::1", true}, {"ff02::1", true},
		{"64:ff9b::808:808", true}, {"2002:0808:0808::1", true},
		{"8.8.8.8", false}, {"1.1.1.1", false}, {"::ffff:8.8.8.8", false},
		{"2606:4700:4700::1111", false},
	}
	for _, tt := range tests {
		t.Run(tt.address, func(t *testing.T) {
			ip := net.ParseIP(tt.address)
			if ip == nil {
				t.Fatal("invalid test address")
			}
			if got := isBlockedIP(ip); got != tt.blocked {
				t.Errorf("isBlockedIP(%s) = %v, want %v", ip, got, tt.blocked)
			}
			if v4 := ip.To4(); v4 != nil && isBlockedIP(v4) != tt.blocked {
				t.Errorf("isBlockedIP(%v) with four-byte representation: want %v", v4, tt.blocked)
			}
		})
	}
}

func TestIsBlockedIP_Invalid(t *testing.T) {
	for _, ip := range []net.IP{nil, {}, {127, 0, 1}, make(net.IP, 17)} {
		if !isBlockedIP(ip) {
			t.Errorf("isBlockedIP(%v) = false, want true", []byte(ip))
		}
	}
}

func TestReservedIPBlockedByURLAndDial(t *testing.T) {
	originalLookup, originalDial := lookupIP, dialResolvedIP
	t.Cleanup(func() { lookupIP, dialResolvedIP = originalLookup, originalDial })
	dialResolvedIP = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		t.Error("blocked IP reached dialResolvedIP")
		return nil, errors.New("unexpected dial")
	}
	for _, address := range []string{"0.1.2.3", "198.18.0.1", "240.0.0.1", "64:ff9b::a9fe:a9fe", "2002:c0a8:0101::1", "invalid"} {
		t.Run(address, func(t *testing.T) {
			lookupIP = func(string) ([]net.IP, error) {
				return []net.IP{net.ParseIP(address)}, nil
			}
			if err := ValidateURL("http://reserved.test"); err == nil {
				t.Error("ValidateURL accepted blocked IP")
			}
			client := SafeHTTPClient(time.Second)
			defer client.CloseIdleConnections()
			if _, err := client.Get("http://reserved.test"); err == nil {
				t.Error("SafeHTTPClient accepted blocked IP")
			}
		})
	}
}
