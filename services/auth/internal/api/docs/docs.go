// Package docs serves the API reference at /docs.
//
// The content is the repository's docs/API.md, embedded at build time rather
// than read from disk, so the endpoint cannot 500 because of a missing file or
// a working directory that is not the repo root. The bytes come from the
// docs package at the repository root, imported here as apidoc; that package
// sits beside API.md because go:embed cannot reach across directories.
package docs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"strings"
	"sync"

	apidoc "github.com/JAAAACCCCCCKKKK/nograph-auth/docs"
	"github.com/go-chi/chi/v5"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
)

// Handler serves the documentation. It holds no dependencies: the content is
// compiled in, so this endpoint works even when the database does not.
type Handler struct{}

// New builds the handler.
func New() *Handler { return &Handler{} }

// Routes mounts the documentation route.
func (h *Handler) Routes(r chi.Router) {
	r.Get("/docs", h.handleDocs)
}

// handleDocs serves the API reference, negotiated on Accept.
//
// A browser asking for text/html gets a rendered page; anything else — curl, a
// generated client, an LLM reading the API — gets the markdown source, which is
// the more useful form for a machine and is byte-identical to docs/API.md.
func (h *Handler) handleDocs(w http.ResponseWriter, r *http.Request) {
	// Vary matters: a cache in front of this would otherwise serve one
	// representation to clients that asked for the other.
	w.Header().Set("Vary", "Accept")

	body, contentType, etag := markdownSource, "text/markdown; charset=utf-8", markdownETag
	if wantsHTML(r.Header.Get("Accept")) {
		rendered, err := renderedHTML()
		if err != nil {
			// Rendering cannot fail for content fixed at build time, but a
			// broken renderer must not take the endpoint down: the markdown
			// source is a complete answer on its own.
			log.Printf("docs: rendering markdown: %v", err)
		} else {
			body, contentType, etag = rendered, "text/html; charset=utf-8", htmlETag()
		}
	}

	// The content cannot change without a new binary, so it is safe to let
	// clients revalidate cheaply.
	w.Header().Set("ETag", etag)
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// wantsHTML reports whether the client would rather have a page than source.
//
// Deliberately crude: browsers send text/html near the front of a long Accept
// list, and everything else either sends */*, a specific type, or nothing. A
// full q-value negotiation would be more correct and would change no outcome
// here.
func wantsHTML(accept string) bool {
	return strings.Contains(accept, "text/html")
}

var (
	markdownSource = apidoc.APIMarkdown
	markdownETag   = etagOf(apidoc.APIMarkdown)

	renderOnce sync.Once
	renderedMu struct {
		html string
		etag string
		err  error
	}
)

// renderedHTML converts the markdown once and caches the result. The source is
// fixed at build time, so rendering it per request would be pure waste.
func renderedHTML() (string, error) {
	renderOnce.Do(func() {
		md := goldmark.New(
			// Tables carry most of this document's content — every DTO and
			// status list is one — so GFM is not optional here.
			goldmark.WithExtensions(extension.GFM),
			// The document links to its own headings from a contents list; without
			// generated IDs those anchors all dangle.
			goldmark.WithParserOptions(parser.WithAutoHeadingID()),
			goldmark.WithRendererOptions(html.WithUnsafe()),
		)

		var buf bytes.Buffer
		if err := md.Convert([]byte(markdownSource), &buf); err != nil {
			renderedMu.err = err
			return
		}

		renderedMu.html = page(buf.String())
		renderedMu.etag = etagOf(renderedMu.html)
	})
	return renderedMu.html, renderedMu.err
}

func htmlETag() string {
	_, _ = renderedHTML()
	return renderedMu.etag
}

// etagOf builds a strong validator from the content itself.
func etagOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// page wraps rendered markdown in a self-contained document.
//
// Everything is inline: no CDN, no external stylesheet, no fonts. The service
// is an API that happens to serve one page, and a documentation endpoint that
// breaks when a third party is unreachable would be worse than no endpoint.
func page(body string) string {
	return `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>NoGraph-Auth API reference</title>
<style>
:root {
  color-scheme: light dark;
  --bg: #ffffff;
  --fg: #1b1f24;
  --muted: #59636e;
  --border: #d1d9e0;
  --code-bg: #f6f8fa;
  --accent: #0969da;
}
@media (prefers-color-scheme: dark) {
  :root {
    --bg: #0d1117;
    --fg: #e6edf3;
    --muted: #9198a1;
    --border: #3d444d;
    --code-bg: #161b22;
    --accent: #4493f8;
  }
}
* { box-sizing: border-box; }
body {
  margin: 0 auto;
  padding: 2rem 1.25rem 6rem;
  max-width: 56rem;
  background: var(--bg);
  color: var(--fg);
  font: 16px/1.6 -apple-system, BlinkMacSystemFont, "Segoe UI", Helvetica, Arial, sans-serif;
}
h1, h2, h3 { line-height: 1.25; margin: 2rem 0 1rem; }
h1 { font-size: 2rem; }
h2 { font-size: 1.5rem; padding-bottom: .3rem; border-bottom: 1px solid var(--border); }
h3 { font-size: 1.15rem; }
h2 code, h3 code { font-size: inherit; }
a { color: var(--accent); text-decoration: none; }
a:hover { text-decoration: underline; }
hr { border: 0; border-top: 1px solid var(--border); margin: 2.5rem 0; }
code {
  background: var(--code-bg);
  padding: .15em .4em;
  border-radius: 6px;
  font: .875em/1.45 ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
}
pre {
  background: var(--code-bg);
  padding: 1rem;
  border-radius: 6px;
  overflow-x: auto;
}
pre code { background: none; padding: 0; }
/* Wide tables scroll inside their own box rather than the page. */
.table-wrap { overflow-x: auto; margin: 1rem 0; }
table { border-collapse: collapse; width: 100%; }
th, td {
  border: 1px solid var(--border);
  padding: .5rem .75rem;
  text-align: left;
  vertical-align: top;
}
th { background: var(--code-bg); font-weight: 600; }
blockquote {
  margin: 1rem 0;
  padding: 0 1rem;
  color: var(--muted);
  border-left: .25rem solid var(--border);
}
</style>
</head>
<body>
` + body + `
<script>
// Tables are wide; give each its own scroll container so the page never
// scrolls sideways on a phone.
for (const t of document.querySelectorAll("table")) {
  const wrap = document.createElement("div");
  wrap.className = "table-wrap";
  t.replaceWith(wrap);
  wrap.appendChild(t);
}
</script>
</body>
</html>
`
}
