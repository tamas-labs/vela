package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tamas-labs/vela/internal/api/gen"
)

// testAPIKey is the API key of the test servers.
const testAPIKey = "test-api-key-0123456789"

func TestAPIKeyRequired(t *testing.T) {
	c := newContract(t)
	s, log := newTestServer(Options{})
	h := s.Handler()

	wrong := []struct {
		name string
		set  func(*http.Request)
	}{
		{"missing", func(*http.Request) {}},
		{"empty", func(r *http.Request) { r.Header.Set("X-API-Key", "") }},
		{"wrong", func(r *http.Request) { r.Header.Set("X-API-Key", "wrong-api-key-0123456789") }},
		{"prefix", func(r *http.Request) { r.Header.Set("X-API-Key", testAPIKey[:len(testAPIKey)-1]) }},
		{"longer", func(r *http.Request) { r.Header.Set("X-API-Key", testAPIKey+"x") }},
		{"other case", func(r *http.Request) { r.Header.Set("X-API-Key", strings.ToUpper(testAPIKey)) }},
		{"other header", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testAPIKey) }},
		{"query", func(r *http.Request) { r.URL.RawQuery = "apiKey=" + testAPIKey }},
	}
	for _, w := range wrong {
		t.Run(w.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
			w.set(req)
			rec := c.serve(t, h, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body: %s", rec.Code, rec.Body)
			}
			if e := decodeError(t, rec); e.Code != gen.ErrorCodeUnauthorized {
				t.Errorf("code = %q, want %q", e.Code, gen.ErrorCodeUnauthorized)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != "" {
				t.Errorf("WWW-Authenticate = %q, want none", got)
			}
		})
	}

	t.Run("right", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
		req.Header.Set("X-API-Key", testAPIKey)
		if rec := c.serve(t, h, req); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body)
		}
	})

	if strings.Contains(log.String(), testAPIKey[:len(testAPIKey)-1]) {
		t.Errorf("the API key is in the log:\n%s", log)
	}
	if !strings.Contains(log.String(), "path=/api/v1/version status=401") {
		t.Errorf("a 401 is not in the access log:\n%s", log)
	}
}

// TestHealthNeedsNoKey checks that GET and HEAD of /health are the only
// requests that pass without the key, whatever key they send.
func TestHealthNeedsNoKey(t *testing.T) {
	c := newContract(t)
	h := NewServer(Options{APIKey: testAPIKey, Engine: engineUp(true)}).Handler()
	for _, key := range []string{"", "wrong-api-key-0123456789", testAPIKey} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req := httptest.NewRequest(method, "/api/v1/health", nil)
			if key != "" {
				req.Header.Set("X-API-Key", key)
			}
			rec := httptest.NewRecorder()
			if method == http.MethodGet {
				rec = c.serve(t, h, req)
			} else {
				h.ServeHTTP(rec, req)
			}
			if rec.Code != http.StatusOK {
				t.Errorf("%s /health with key %q: status = %d, want 200", method, key, rec.Code)
			}
		}
	}
}

// TestNoRouteProbingWithoutKey checks that without the key an unknown route,
// a wrong method and a path near /health are a 401, not a 404 or 405, and
// that with the key they are the 404 or 405.
func TestNoRouteProbingWithoutKey(t *testing.T) {
	h := NewServer(Options{APIKey: testAPIKey}).Handler()
	for _, tc := range []struct {
		method, target string
		withKey        int
	}{
		{http.MethodGet, "/api/v1/nothing", http.StatusNotFound},
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, "/api/v1/health/", http.StatusNotFound},
		{http.MethodGet, "/api/v1/HEALTH", http.StatusNotFound},
		{http.MethodPost, "/api/v1/health", http.StatusMethodNotAllowed},
		{http.MethodPut, "/api/v1/torrents/" + testHash, http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/v1/version", http.StatusOK},
	} {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("without the key: status = %d, want 401", rec.Code)
			}
			if got := rec.Header().Get("Allow"); got != "" {
				t.Errorf("without the key: Allow = %q, want none", got)
			}

			req := httptest.NewRequest(tc.method, tc.target, nil)
			req.Header.Set("X-API-Key", testAPIKey)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.withKey {
				t.Errorf("with the key: status = %d, want %d", rec.Code, tc.withKey)
			}
		})
	}
}

// TestAPIKeyBeforeBody checks that a request without the key is refused
// before its body is read: a body over the limit is a 401, not a 413.
func TestAPIKeyBeforeBody(t *testing.T) {
	h := NewServer(Options{APIKey: testAPIKey}).Handler()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/torrents", strings.NewReader(strings.Repeat("x", maxJSONBody+1)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

// TestEmptyAPIKeyLetsNothingThrough checks that a server without a key
// refuses every request but /health, an empty X-API-Key header too.
func TestEmptyAPIKeyLetsNothingThrough(t *testing.T) {
	h := NewServer(Options{Engine: engineUp(true)}).Handler()
	for _, set := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
		if set {
			req.Header.Set("X-API-Key", "")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("header set %v: status = %d, want 401", set, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("/health: status = %d, want 200", rec.Code)
	}
}
