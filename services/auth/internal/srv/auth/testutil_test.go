package auth

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// roundTripFunc adapts a function to http.RoundTripper, so a test can shape
// exactly the responses a provider's HTTP calls receive.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// redirectingClient returns an *http.Client that transparently rewrites every
// request's scheme and host to ts, keeping the path and query untouched. Both
// providers' profile fetchers take an already-authorized *http.Client and call
// a fixed, hardcoded provider URL - this is what lets a test exercise that
// exact code path against a local server instead of the real API.
func redirectingClient(t *testing.T, ts *httptest.Server) *http.Client {
	t.Helper()

	target, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parsing test server URL: %v", err)
	}

	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			req = req.Clone(req.Context())
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			return http.DefaultTransport.RoundTrip(req)
		}),
	}
}
