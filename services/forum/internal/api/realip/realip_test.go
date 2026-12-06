package realip

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// seen sends one request through Middleware and returns the RemoteAddr the
// next handler saw.
func seen(t *testing.T, trusted string, remote string, headers http.Header) string {
	t.Helper()
	prefixes, err := ParseTrusted(trusted)
	if err != nil {
		t.Fatalf("ParseTrusted(%q): %v", trusted, err)
	}
	var got string
	handler := Middleware(prefixes)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = remote
	for name, values := range headers {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	handler.ServeHTTP(httptest.NewRecorder(), req)
	return got
}

// Every header a client might use to pick its own address.
func spoofed() http.Header {
	return http.Header{
		"X-Forwarded-For": {"203.0.113.66"},
		"X-Real-Ip":       {"203.0.113.67"},
		"True-Client-Ip":  {"203.0.113.68"},
	}
}

// Reached directly, or by anyone who is not a trusted proxy, the service uses
// the connection's address, whatever the headers say.
func TestForwardingHeadersAreIgnoredFromAnUntrustedPeer(t *testing.T) {
	for _, tc := range []struct{ name, trusted, remote string }{
		{"nobody is trusted", "", "198.51.100.9:4321"},
		{"the peer is not a trusted proxy", "10.42.0.0/16", "198.51.100.9:4321"},
		{"the peer cannot be read", "10.42.0.0/16", "@"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := seen(t, tc.trusted, tc.remote, spoofed()); got != tc.remote {
				t.Errorf("RemoteAddr = %q, want the connection's %q", got, tc.remote)
			}
		})
	}
}

func TestTheClientIsTheRightmostAddressNoTrustedProxyIs(t *testing.T) {
	for _, tc := range []struct {
		name, trusted, remote string
		xff                   []string
		want                  string
	}{
		{"one proxy", "10.42.0.0/16", "10.42.0.7:51000", []string{"198.51.100.9"}, "198.51.100.9"},
		// What a client sent comes first, and is passed over.
		{"a client's own entries are passed over", "10.42.0.0/16", "10.42.0.7:51000",
			[]string{"203.0.113.66, 203.0.113.67, 198.51.100.9"}, "198.51.100.9"},
		{"a chain of trusted proxies", "10.42.0.0/16, 192.0.2.10", "10.42.0.7:51000",
			[]string{"203.0.113.66, 198.51.100.9, 192.0.2.10"}, "198.51.100.9"},
		// Several header lines are one list, in order.
		{"several header lines", "10.42.0.0/16, 192.0.2.10", "10.42.0.7:51000",
			[]string{"203.0.113.66, 198.51.100.9", "192.0.2.10"}, "198.51.100.9"},
		{"an entry with a port", "10.42.0.0/16", "10.42.0.7:51000", []string{"198.51.100.9:6000"}, "198.51.100.9"},
		{"IPv6", "fd00::/8", "[fd00::7]:51000", []string{"2001:db8::9"}, "2001:db8::9"},
		{"a bracketed IPv6 entry with a port", "fd00::/8", "[fd00::7]:51000", []string{"[2001:db8::9]:6000"}, "2001:db8::9"},
		// An IPv4 peer on a dual-stack listener is still an IPv4 address.
		{"an IPv4-mapped peer", "10.42.0.0/16", "[::ffff:10.42.0.7]:51000", []string{"198.51.100.9"}, "198.51.100.9"},
		// Not something a trusted proxy writes, so the walk stops at the last
		// address a trusted proxy vouched for.
		{"garbage", "10.42.0.0/16", "10.42.0.7:51000", []string{"198.51.100.9, unknown, 10.42.0.8"}, "10.42.0.8"},
		{"garbage straight away", "10.42.0.0/16", "10.42.0.7:51000", []string{"198.51.100.9, unknown"}, "10.42.0.7"},
		// Every hop trusted: the client is inside the trusted range itself.
		{"every hop trusted", "10.42.0.0/16", "10.42.0.7:51000", []string{"10.42.0.8, 10.42.0.9"}, "10.42.0.8"},
		{"no header", "10.42.0.0/16", "10.42.0.7:51000", nil, "10.42.0.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := seen(t, tc.trusted, tc.remote, http.Header{"X-Forwarded-For": tc.xff}); got != tc.want {
				t.Errorf("RemoteAddr = %q, want %q", got, tc.want)
			}
		})
	}
}

// A proxy that does not strip them passes a client's X-Real-IP and
// True-Client-IP through untouched - Traefik does with the latter - so even a
// trusted proxy's request is not believed on them.
func TestOnlyXForwardedForIsRead(t *testing.T) {
	headers := http.Header{
		"X-Real-Ip":      {"203.0.113.67"},
		"True-Client-Ip": {"203.0.113.68"},
	}
	if got := seen(t, "10.42.0.0/16", "10.42.0.7:51000", headers); got != "10.42.0.7" {
		t.Errorf("RemoteAddr = %q, want the proxy's own address", got)
	}
	headers.Set("X-Forwarded-For", "198.51.100.9")
	if got := seen(t, "10.42.0.0/16", "10.42.0.7:51000", headers); got != "198.51.100.9" {
		t.Errorf("RemoteAddr = %q, want X-Forwarded-For's client", got)
	}
}

func TestParseTrusted(t *testing.T) {
	got, err := ParseTrusted(" 10.42.0.1/16 , ,192.0.2.7, fd00::/8, ::ffff:192.0.2.8, fe80::1%eth0,")
	if err != nil {
		t.Fatalf("ParseTrusted: %v", err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("10.42.0.0/16"), // masked
		netip.MustParsePrefix("192.0.2.7/32"), // one address
		netip.MustParsePrefix("fd00::/8"),
		netip.MustParsePrefix("192.0.2.8/32"), // unmapped
		netip.MustParsePrefix("fe80::1/128"),  // zone dropped
	}
	if len(got) != len(want) {
		t.Fatalf("ParseTrusted = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %v, want %v", i, got[i], want[i])
		}
	}

	if got, err := ParseTrusted(" , "); err != nil || got != nil {
		t.Errorf("an empty list = %v, %v; want nothing trusted", got, err)
	}
}

func TestParseTrustedRefusesWhatItCannotUse(t *testing.T) {
	for raw, want := range map[string]string{
		"10.42.0.0/16, traefik": `"traefik" is not`,
		"10.42.0.0/33":          `"10.42.0.0/33" is not`,
		"0.0.0.0/0":             "trusts every address",
		"::/0":                  "trusts every address",
	} {
		_, err := ParseTrusted(raw)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseTrusted(%q) = %v, want an error saying %s", raw, err, want)
		}
	}
}
