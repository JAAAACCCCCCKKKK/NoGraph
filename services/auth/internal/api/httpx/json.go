// Package httpx holds the small HTTP helpers shared by every API subpackage.
// It exists so that feature packages depend on a common vocabulary rather than
// on each other.
package httpx

import (
	"encoding/json"
	"net/http"
)

// WriteJSON writes payload as a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// WriteError writes a JSON error body. Every error response in the API has the
// same {"error": "..."} shape, so clients can parse failures uniformly.
func WriteError(w http.ResponseWriter, status int, message string) {
	WriteJSON(w, status, map[string]string{"error": message})
}
