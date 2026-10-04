// Package httpx holds the small HTTP helpers shared by every API subpackage.
// It exists so that feature packages depend on a common vocabulary rather than
// on each other.
package httpx

import (
	"encoding/json"
	"log"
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

// maxBodyBytes caps a JSON request body. The largest legitimate one is a post
// or message at its length limit, which this leaves comfortable room for.
const maxBodyBytes = 256 << 10

// DecodeJSON reads a JSON request body into dst, refusing oversized bodies and
// unknown fields. On failure it has already written the 400 and returns false.
//
// Unknown fields are refused rather than ignored so that a typo in a field
// name is an error the client sees, not a silent no-op.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

// ServerError logs the cause of a failure and answers 500 without it. The
// cause names tables, hosts and queries, which belong in the log and not in a
// response.
func ServerError(w http.ResponseWriter, doing string, err error) {
	log.Printf("%s: %v", doing, err)
	WriteError(w, http.StatusInternalServerError, "internal server error")
}
