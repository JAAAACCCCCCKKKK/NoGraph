// Package docs carries the repository's written documentation, embedded into
// the binary so the service can serve it without depending on files being
// present next to the executable at runtime.
//
// The Go file lives beside API.md because go:embed cannot reach outside its own
// package directory — a `..` in an embed path is rejected outright — so the
// embedder and the file it embeds have to share a directory. Serving it is
// internal/api/docs' job; this package only carries the bytes.
package docs

import _ "embed"

// APIMarkdown is the full API reference, embedded at build time.
//
// This is the same docs/API.md that internal/api/routes_doc_test.go checks
// against the live router, so what is served can never drift from what is
// committed.
//
//go:embed API.md
var APIMarkdown string
