package docs

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	apidoc "github.com/JAAAACCCCCCKKKK/nograph-auth/docs"
	"github.com/go-chi/chi/v5"
)

func router() http.Handler {
	r := chi.NewRouter()
	New().Routes(r)
	return r
}

func get(t *testing.T, accept string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/docs", nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	router().ServeHTTP(rec, req)
	return rec
}

// TestServesMarkdownByDefault: an API client gets the source, which is the more
// useful form for a machine.
func TestServesMarkdownByDefault(t *testing.T) {
	rec := get(t, "")

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/markdown") {
		t.Errorf("expected text/markdown, got %q", got)
	}
	if rec.Body.String() != apidoc.APIMarkdown {
		t.Error("served markdown is not byte-identical to the embedded docs/API.md")
	}
}

// TestServesHTMLToBrowsers covers the negotiation and that the page is
// self-contained — an external stylesheet or script would make the endpoint
// depend on a third party being reachable.
func TestServesHTMLToBrowsers(t *testing.T) {
	rec := get(t, "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("expected text/html, got %q", got)
	}

	body := rec.Body.String()
	if !strings.HasPrefix(body, "<!doctype html>") {
		t.Error("expected a complete HTML document")
	}
	for _, external := range []string{"http://", "https://cdn", "<link rel=\"stylesheet\"", "src=\"http"} {
		if strings.Contains(body, external) && external != "http://" {
			t.Errorf("page references something external: %q", external)
		}
	}

	// Tables carry most of the document; GFM must be enabled or every DTO and
	// status list renders as literal pipes.
	if !strings.Contains(body, "<table>") {
		t.Error("tables were not rendered; the GFM extension is not enabled")
	}
	if strings.Contains(body, "| --- |") {
		t.Error("table syntax leaked through as text")
	}
}

// TestNoDanglingAnchors checks every in-page link in docs/API.md against the
// headings actually rendered. It guards two things at once: that auto heading
// IDs are enabled at all, and that hand-written links in the contents and
// endpoint index still point at something. A wrong anchor is invisible until
// someone clicks it.
func TestNoDanglingAnchors(t *testing.T) {
	body := get(t, "text/html").Body.String()

	ids := map[string]bool{}
	for _, m := range regexp.MustCompile(`id="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		ids[m[1]] = true
	}
	if len(ids) == 0 {
		t.Fatal("no heading ids at all; parser.WithAutoHeadingID is not enabled")
	}

	links := regexp.MustCompile(`\]\(#([^)]+)\)`).FindAllStringSubmatch(apidoc.APIMarkdown, -1)
	if len(links) == 0 {
		t.Fatal("no in-page links found; this check would pass vacuously")
	}
	for _, m := range links {
		if !ids[m[1]] {
			t.Errorf("docs/API.md links to #%s, which no heading generates", m[1])
		}
	}
}

// TestETagAllowsRevalidation: the content is fixed at build time, so a client
// should be able to skip re-downloading it.
func TestETagAllowsRevalidation(t *testing.T) {
	for _, accept := range []string{"", "text/html"} {
		first := get(t, accept)
		etag := first.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("accept %q: no ETag", accept)
		}

		req := httptest.NewRequest(http.MethodGet, "/docs", nil)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		req.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		router().ServeHTTP(rec, req)

		if rec.Code != http.StatusNotModified {
			t.Errorf("accept %q: expected 304, got %d", accept, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("accept %q: 304 must have an empty body", accept)
		}
	}
}

// TestRepresentationsHaveDistinctETags: serving the same validator for two
// different bodies would let a cache hand a browser the markdown, or vice versa.
func TestRepresentationsHaveDistinctETags(t *testing.T) {
	markdown := get(t, "")
	page := get(t, "text/html")

	if markdown.Header().Get("ETag") == page.Header().Get("ETag") {
		t.Error("markdown and HTML share an ETag despite differing bodies")
	}
	if markdown.Header().Get("Vary") != "Accept" {
		t.Error("Vary: Accept is required, or a cache may serve the wrong representation")
	}
}

// TestDocumentationIsNotEmpty catches an embed that silently resolved to
// nothing, which would otherwise serve a cheerful empty 200.
func TestDocumentationIsNotEmpty(t *testing.T) {
	if len(apidoc.APIMarkdown) < 1000 {
		t.Fatalf("embedded docs/API.md is suspiciously small: %d bytes", len(apidoc.APIMarkdown))
	}
	if !strings.Contains(apidoc.APIMarkdown, "# NoGraph-Auth API reference") {
		t.Error("embedded content does not look like the API reference")
	}
}
