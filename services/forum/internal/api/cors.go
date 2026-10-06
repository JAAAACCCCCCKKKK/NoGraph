package api

import "net/http"

// cors answers cross-origin requests from the configured SPA origins.
//
// Notably absent: Access-Control-Allow-Credentials. A client authenticates with
// an Authorization header, not a cookie, so the browser never needs to attach
// credentials cross-origin. Leaving it off means a hostile page cannot ride a
// logged-in user's cookies even if an origin check is ever loosened.
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")

		if origin != "" && s.originAllowed(origin) {
			// Echo the specific origin rather than "*", and Vary on Origin so
			// caches never serve one origin's response to another.
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "600")
		}

		// Preflight ends here whether or not the origin was allowed. A
		// disallowed origin simply receives no CORS headers, and the browser
		// blocks the real request on its own.
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// originAllowed reports whether origin is in the configured allowlist. Matching
// is exact: no wildcards, no prefix matching, no suffix matching. Prefix and
// suffix rules are the usual source of CORS bypasses, since "evil-example.com"
// suffix-matches "example.com".
func (s *Server) originAllowed(origin string) bool {
	for _, allowed := range s.Cfg.CORSAllowedOrigins {
		if allowed == origin {
			return true
		}
	}
	return false
}
