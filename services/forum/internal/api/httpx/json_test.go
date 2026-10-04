package httpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func errorBody(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response %q is not a JSON object: %v", rec.Body.String(), err)
	}
	return body["error"]
}

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusCreated, map[string]int{"id": 7})

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want 201", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"id":7}` {
		t.Errorf("body = %s", got)
	}
}

// Every error in the API has one shape, so a client parses failures one way.
func TestWriteErrorHasOneShape(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, http.StatusTeapot, "short and stout")

	if rec.Code != http.StatusTeapot || errorBody(t, rec) != "short and stout" {
		t.Errorf("got %d %s", rec.Code, rec.Body.String())
	}
}

type payload struct {
	Name string `json:"name"`
}

func decode(body string) (payload, bool, *httptest.ResponseRecorder) {
	var dst payload
	rec := httptest.NewRecorder()
	ok := DecodeJSON(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), &dst)
	return dst, ok, rec
}

func TestDecodeJSON(t *testing.T) {
	dst, ok, rec := decode(`{"name":"alice"}`)
	if !ok || dst.Name != "alice" {
		t.Fatalf("decoded %+v, ok = %v", dst, ok)
	}
	// Nothing is written on success: the handler still owns the response.
	if rec.Body.Len() != 0 {
		t.Errorf("DecodeJSON wrote %q on success", rec.Body.String())
	}
}

func TestDecodeJSONRefusals(t *testing.T) {
	cases := map[string]string{
		"not json":   `name=alice`,
		"empty body": ``,
		"wrong type": `{"name":7}`,
		// A typo in a field name is an error the client sees, not a silent
		// no-op that leaves them wondering why nothing changed.
		"unknown field": `{"nmae":"alice"}`,
		"oversized":     `{"name":"` + strings.Repeat("x", maxBodyBytes) + `"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, ok, rec := decode(body)
			if ok {
				t.Fatal("DecodeJSON accepted it")
			}
			if rec.Code != http.StatusBadRequest || errorBody(t, rec) != "invalid request body" {
				t.Errorf("got %d %s, want the 400 already written", rec.Code, rec.Body.String())
			}
		})
	}
}

// The cause of a 500 names tables, hosts and queries. It goes to the log and
// never to the caller.
func TestServerErrorLogsTheCauseAndHidesIt(t *testing.T) {
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(previous)

	rec := httptest.NewRecorder()
	ServerError(rec, "loading thread", errors.New(`dial tcp 10.0.0.5:5432: connection refused`))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, "10.0.0.5") || strings.Contains(body, "refused") {
		t.Errorf("the response leaks the cause: %s", body)
	}
	if got := logged.String(); !strings.Contains(got, "loading thread") || !strings.Contains(got, "10.0.0.5:5432") {
		t.Errorf("the log lost the cause: %q", got)
	}
}
