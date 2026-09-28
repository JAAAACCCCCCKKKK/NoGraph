package api

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/JAAAACCCCCCKKKK/nograph-auth/internal/config"
	"github.com/go-chi/chi/v5"
)

// apiDocPath is the single source of truth for the HTTP surface. Nothing else
// in the repo restates endpoint shapes, so this is the only file to keep in
// step with the router.
const apiDocPath = "../../docs/API.md"

// TestAPIDocDocumentsEveryRoute keeps API.md honest. A route added without a
// matching entry, or an entry left behind after a route is renamed, fails here
// rather than misleading someone integrating against it.
//
// It checks only that each mounted route appears. Whether the documented
// request and response shapes still match the handlers is not something this
// can see, and still needs a human.
func TestAPIDocDocumentsEveryRoute(t *testing.T) {
	raw, err := os.ReadFile(apiDocPath)
	if err != nil {
		t.Fatalf("reading %s: %v", apiDocPath, err)
	}
	doc := string(raw)

	router := NewRouter(&Server{
		Cfg: &config.Config{
			AppEnv:             "test",
			GitHubClientID:     "id",
			GitHubClientSecret: "secret",
			// Both providers configured, so this walk - and therefore the doc
			// check below - covers Google's routes too, not just GitHub's.
			GoogleClientID:     "id",
			GoogleClientSecret: "secret",
			PublicBaseURL:      "http://127.0.0.1:8080",
		},
		Redis: testRedis(t),
	})

	mounted := map[string]bool{}
	err = chi.Walk(router.(chi.Routes),
		func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			// Normalise to what a caller actually types. chi reports the root
			// as "/*", and a sub-router's index route as "/auth/tokens/" —
			// both of which serve the un-suffixed path too.
			route = strings.TrimSuffix(route, "/*")
			route = strings.TrimSuffix(route, "/")
			if route == "" {
				route = "/"
			}
			mounted[method+" "+route] = true
			return nil
		})
	if err != nil {
		t.Fatalf("walking routes: %v", err)
	}

	if len(mounted) == 0 {
		t.Fatal("no routes were walked; the check would pass vacuously")
	}

	for route := range mounted {
		method, path, _ := strings.Cut(route, " ")
		// API.md documents paths under a "### `METHOD /path`" heading, and
		// chi's {param} placeholders are written the same way there.
		if !strings.Contains(doc, "`"+method+" "+path+"`") {
			t.Errorf("%s does not document %s %s", apiDocPath, method, path)
		}
	}
}
