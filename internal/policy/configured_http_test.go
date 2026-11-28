package policy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Replace the default dialer as well so the unfixed client cannot contact a
// real endpoint. All successful connections go only to the httptest server.
func configuredHTTPTestNetwork(t *testing.T, dial func(context.Context, string, string, time.Duration) (net.Conn, error)) {
	t.Helper()
	originalLookup, originalDial, originalTransport := lookupIP, dialResolvedIP, http.DefaultTransport
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dial(ctx, network, address, time.Second)
	}
	http.DefaultTransport = transport
	dialResolvedIP = dial
	lookupIP = func(string) ([]net.IP, error) { return nil, errors.New("unexpected DNS lookup") }
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		lookupIP, dialResolvedIP, http.DefaultTransport = originalLookup, originalDial, originalTransport
	})
}

func TestConfiguredHTTPClientRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, r.URL.Query().Get("target"), http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	configuredHTTPTestNetwork(t, func(ctx context.Context, network, _ string, timeout time.Duration) (net.Conn, error) {
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, server.Listener.Addr().String())
	})
	for _, tt := range []struct {
		name, target string
		blocked      bool
	}{
		{"same host", "/done", false},
		{"different host", "http://other.test/done", true},
		{"different port", "http://127.0.0.1:1/done", true},
		{"metadata", "http://169.254.169.254/latest/meta-data/", true},
		{"different scheme", "ftp://127.0.0.1/done", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := ConfiguredHTTPClient(time.Second, true)
			defer client.CloseIdleConnections()
			response, err := client.Get(server.URL + "/start?target=" + url.QueryEscape(tt.target))
			if response != nil {
				response.Body.Close()
			}
			if tt.blocked {
				if err == nil || !strings.Contains(err.Error(), "redirect violation") {
					t.Fatalf("redirect error = %v, want policy rejection", err)
				}
			} else if err != nil || response.StatusCode != http.StatusNoContent {
				t.Fatalf("same-host redirect failed: response=%v error=%v", response, err)
			}
		})
	}
}

func TestConfiguredHTTPClientBlocksMetadata(t *testing.T) {
	dials := 0
	configuredHTTPTestNetwork(t, func(context.Context, string, string, time.Duration) (net.Conn, error) {
		dials++
		return nil, errors.New("unexpected dial")
	})
	for _, address := range []string{
		"169.254.169.254", "169.254.0.1", "169.254.255.255", "fe80::1", "febf::1",
		"fd00:ec2::254", "100.100.100.200", "::ffff:169.254.169.254",
	} {
		for _, dns := range []bool{false, true} {
			t.Run(address+"/dns="+map[bool]string{false: "false", true: "true"}[dns], func(t *testing.T) {
				lookupIP = func(string) ([]net.IP, error) {
					return []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP(address)}, nil
				}
				host := address
				if dns {
					host = "metadata.test"
				}
				client := ConfiguredHTTPClient(time.Second, true)
				defer client.CloseIdleConnections()
				_, err := client.Get("http://" + net.JoinHostPort(host, "80"))
				if err == nil || !strings.Contains(err.Error(), "metadata") {
					t.Errorf("error = %v, want metadata rejection", err)
				}
				if dials != 0 {
					t.Errorf("dial calls = %d, want 0", dials)
				}
			})
		}
	}
}

func TestConfiguredHTTPClientDialsValidatedIP(t *testing.T) {
	var dialed string
	configuredHTTPTestNetwork(t, func(_ context.Context, _, address string, _ time.Duration) (net.Conn, error) {
		dialed = address
		return nil, errors.New("dial captured")
	})
	lookups := 0
	lookupIP = func(string) ([]net.IP, error) {
		lookups++
		if lookups > 1 {
			return []net.IP{net.ParseIP("169.254.169.254")}, nil
		}
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}
	client := ConfiguredHTTPClient(time.Second, true)
	defer client.CloseIdleConnections()
	_, _ = client.Get("http://trusted.test:8080/mcp")
	if lookups != 1 || dialed != "127.0.0.1:8080" {
		t.Fatalf("lookups=%d dialed=%q, want one lookup and 127.0.0.1:8080", lookups, dialed)
	}
}

func TestConfiguredHTTPClientResolutionFailures(t *testing.T) {
	configuredHTTPTestNetwork(t, func(context.Context, string, string, time.Duration) (net.Conn, error) {
		t.Error("invalid resolution reached dialer")
		return nil, errors.New("unexpected dial")
	})
	for _, tt := range []struct {
		name string
		ips  []net.IP
		err  error
	}{
		{"lookup error", nil, errors.New("lookup failed")},
		{"empty result", nil, nil},
		{"invalid IP", []net.IP{nil}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lookupIP = func(string) ([]net.IP, error) { return tt.ips, tt.err }
			client := ConfiguredHTTPClient(time.Second, true)
			defer client.CloseIdleConnections()
			if _, err := client.Get("http://trusted.test"); err == nil {
				t.Fatal("invalid resolution accepted")
			}
		})
	}
}

func TestConfiguredHTTPClientWithoutPrivateOptIn(t *testing.T) {
	configuredHTTPTestNetwork(t, func(context.Context, string, string, time.Duration) (net.Conn, error) {
		t.Error("private target reached dialer")
		return nil, errors.New("unexpected dial")
	})
	client := ConfiguredHTTPClient(time.Second, false)
	defer client.CloseIdleConnections()
	if _, err := client.Get("http://127.0.0.1"); err == nil {
		t.Fatal("private address accepted without opt-in")
	}
}

func TestConfiguredHTTPClientRedirectRequiresOriginalAuthority(t *testing.T) {
	client := ConfiguredHTTPClient(time.Second, true)
	defer client.CloseIdleConnections()
	original := &http.Request{URL: &url.URL{Scheme: "http", Host: "trusted.test:8080"}}
	other := &http.Request{URL: &url.URL{Scheme: "http", Host: "other.test:8080"}}
	for _, tt := range []struct {
		name string
		req  *http.Request
		via  []*http.Request
	}{
		{"missing history", original, nil},
		{"missing request", nil, []*http.Request{original}},
		{"missing target URL", &http.Request{}, []*http.Request{original}},
		{"missing original request", original, []*http.Request{nil}},
		{"missing original URL", original, []*http.Request{{}}},
		{"compare first request", other, []*http.Request{original, other}},
		{"case differs", &http.Request{URL: &url.URL{Scheme: "http", Host: "TRUSTED.test:8080"}}, []*http.Request{original}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := client.CheckRedirect(tt.req, tt.via); err == nil {
				t.Fatal("redirect accepted without matching original authority")
			}
		})
	}
}
