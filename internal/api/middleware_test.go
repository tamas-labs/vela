package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// logBuffer collects the log lines of a Server.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// engineUp is an EngineState that is always the same.
type engineUp bool

func (up engineUp) EngineAvailable() bool { return bool(up) }

func (engineUp) EngineInfo() engine.Info { return engine.Info{Name: "fake", Version: "v0.0.0"} }

// newTestServer returns a Server that logs everything, from debug level, into
// the returned buffer. Its API key is testAPIKey and its torrent client is up
// unless opts sets them.
func newTestServer(opts Options) (*Server, *logBuffer) {
	if opts.APIKey == "" {
		opts.APIKey = testAPIKey
	}
	if opts.Engine == nil {
		opts.Engine = engineUp(true)
	}
	var log logBuffer
	opts.Logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return NewServer(opts), &log
}

// decodeError returns the error of a response in the format of the spec.
func decodeError(t *testing.T, rec *httptest.ResponseRecorder) gen.ErrorBody {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var body gen.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not an Error: %v; body: %s", err, rec.Body)
	}
	return body.Error
}

func TestHealthAndVersion(t *testing.T) {
	c := newContract(t)
	s, _ := newTestServer(Options{Version: "v1.2.3", Started: time.Now().Add(-90 * time.Second)})
	h := s.Handler()

	// /health needs no API key, /version does.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	rec := c.serve(t, h, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health: status = %d, want 200", rec.Code)
	}
	var health gen.Health
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health.Status != gen.HealthStatusOK || health.Version != "v1.2.3" || health.UptimeSeconds < 90 || health.UptimeSeconds > 100 {
		t.Errorf("health = %+v, want ok, v1.2.3, about 90s", health)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	rec = c.serve(t, h, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("version: status = %d, want 200", rec.Code)
	}
	var version gen.Version
	if err := json.Unmarshal(rec.Body.Bytes(), &version); err != nil {
		t.Fatal(err)
	}
	if want := (gen.Version{Version: "v1.2.3", ApiVersion: APIVersion}); version != want {
		t.Errorf("version = %+v, want %+v", version, want)
	}
}

// TestHealthEngineDown checks that the health is a 503, with the version of
// the daemon, while the torrent client is down.
func TestHealthEngineDown(t *testing.T) {
	s, _ := newTestServer(Options{Version: "v1.2.3", Engine: engineUp(false)})
	rec := newContract(t).serve(t, s.Handler(), httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var health gen.Health
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if health.Status != gen.HealthStatusEngineUnavailable || health.Version != "v1.2.3" {
		t.Errorf("health = %+v, want engine_unavailable, v1.2.3", health)
	}
}

// TestAPIVersionMatchesSpec keeps APIVersion and info.version of the spec equal.
func TestAPIVersionMatchesSpec(t *testing.T) {
	doc, err := loadSpec(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if doc.Info.Version != APIVersion {
		t.Errorf("APIVersion = %q, the spec says %q", APIVersion, doc.Info.Version)
	}
}

func TestUnknownRouteIsJSON(t *testing.T) {
	h := NewServer(Options{APIKey: testAPIKey}).Handler()
	for _, tc := range []struct {
		method, target string
		status         int
		code           gen.ErrorCode
		allow          string
	}{
		{http.MethodGet, "/api/v1/nothing", http.StatusNotFound, gen.ErrorCodeNotFound, ""},
		{http.MethodGet, "/", http.StatusNotFound, gen.ErrorCodeNotFound, ""},
		{http.MethodGet, "/api/v1/torrents/" + testHash + "/nothing", http.StatusNotFound, gen.ErrorCodeNotFound, ""},
		{http.MethodPost, "/api/v1/health", http.StatusMethodNotAllowed, gen.ErrorCodeMethodNotAllowed, "GET, HEAD"},
		{http.MethodPut, "/api/v1/torrents/" + testHash, http.StatusMethodNotAllowed, gen.ErrorCodeMethodNotAllowed, "DELETE, GET, HEAD, PATCH"},
	} {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, nil)
			req.Header.Set("X-API-Key", testAPIKey)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tc.status, rec.Body)
			}
			if e := decodeError(t, rec); e.Code != tc.code {
				t.Errorf("code = %q, want %q", e.Code, tc.code)
			}
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Errorf("Allow = %q, want %q", got, tc.allow)
			}
		})
	}
}

// panicServer panics in GetHealth.
type panicServer struct {
	*Server
}

func (panicServer) GetHealth(context.Context, gen.GetHealthRequestObject) (gen.GetHealthResponseObject, error) {
	panic("boom")
}

func TestPanicIsJSON500(t *testing.T) {
	s, log := newTestServer(Options{})
	h := s.handler(panicServer{s})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	req.Header.Set("X-Request-ID", "panic-1")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if e := decodeError(t, rec); e.Code != gen.ErrorCodeInternal || e.Message != "internal error" {
		t.Errorf("error = %+v, want internal, with no details", e)
	}
	out := log.String()
	for _, want := range []string{
		`level=ERROR msg=panic request_id=panic-1 method=GET path=/api/v1/health panic=boom stack=`,
		// The access log is outside the recovery: it logs the 500.
		`level=WARN msg=request request_id=panic-1 method=GET path=/api/v1/health status=500`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log does not contain %q:\n%s", want, out)
		}
	}

	// The server goes on.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("after the panic: status = %d, want 200", rec.Code)
	}
}

func TestPanicAfterResponseBegan(t *testing.T) {
	s, _ := newTestServer(Options{})
	h := s.recoverPanic(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		panic("boom")
	}))
	// The response cannot be replaced: the connection is cut.
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Errorf("recovered %v, want http.ErrAbortHandler", v)
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	t.Error("the panic did not go on")
}

func TestErrAbortHandlerPassesThrough(t *testing.T) {
	s, log := newTestServer(Options{})
	h := s.recoverPanic(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Errorf("recovered %v, want http.ErrAbortHandler", v)
		}
		if strings.Contains(log.String(), "msg=panic") {
			t.Errorf("an aborted handler is logged as a panic:\n%s", log)
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}

func TestBodyLimit(t *testing.T) {
	a := newTorrentAPI(t, 2)
	c, h := a.c, a.h

	magnet := `{"magnet":"magnet:?xt=urn:btih:` + testHash + `"}`
	bigJSON := `{"magnet":"` + strings.Repeat("a", maxJSONBody) + `"}`

	multipartBody := func(size int) (string, string) {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		fw, err := mw.CreateFormFile("file", "x.torrent")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(bytes.Repeat([]byte("x"), size)); err != nil {
			t.Fatal(err)
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}
		return mw.FormDataContentType(), b.String()
	}
	smallForm, smallBody := multipartBody(maxJSONBody * 2)
	bigForm, bigBody := multipartBody(maxMultipartBody)

	for _, tc := range []struct {
		name, ctype, body string
		// chunked hides the length, so that the limit is hit while reading.
		chunked bool
		want    int
	}{
		{"small JSON", "application/json", magnet, false, http.StatusCreated},
		{"JSON over 64 KiB, by length", "application/json", bigJSON, false, http.StatusRequestEntityTooLarge},
		{"JSON over 64 KiB, while read", "application/json", bigJSON, true, http.StatusRequestEntityTooLarge},
		// Read whole, but it is no .torrent file.
		{"multipart over 64 KiB", smallForm, smallBody, false, http.StatusBadRequest},
		{"multipart over 10 MiB, by length", bigForm, bigBody, false, http.StatusRequestEntityTooLarge},
		{"multipart over 10 MiB, while read", bigForm, bigBody, true, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/torrents", strings.NewReader(tc.body))
			if tc.chunked {
				req.ContentLength = -1
			}
			req.Header.Set("Content-Type", tc.ctype)
			req.Header.Set("X-API-Key", testAPIKey)
			rec := c.serve(t, h, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, tc.want, rec.Body)
			}
			if tc.want == http.StatusRequestEntityTooLarge {
				if e := decodeError(t, rec); e.Code != gen.ErrorCodeRequestTooLarge {
					t.Errorf("code = %q, want %q", e.Code, gen.ErrorCodeRequestTooLarge)
				}
			}
		})
	}
}

func TestRequestID(t *testing.T) {
	s, log := newTestServer(Options{})
	h := s.Handler()
	for _, tc := range []struct {
		name, sent string
		kept       bool
	}{
		{"kept", "abc-123_X.y", true},
		{"none", "", false},
		{"too long", strings.Repeat("a", maxRequestIDLen+1), false},
		{"unsafe characters", "a b\nlevel=ERROR", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
			if tc.sent != "" {
				req.Header.Set("X-Request-ID", tc.sent)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			got := rec.Header().Get("X-Request-ID")
			if tc.kept && got != tc.sent {
				t.Errorf("X-Request-ID = %q, want %q", got, tc.sent)
			}
			if !tc.kept && (got == tc.sent || !validRequestID(got)) {
				t.Errorf("X-Request-ID = %q, want a new one", got)
			}
			if !strings.Contains(log.String(), "request_id="+got+" ") {
				t.Errorf("log has no line with request_id=%s:\n%s", got, log)
			}
		})
	}
}

func TestAccessLog(t *testing.T) {
	const key = "secret-api-key-value"
	s, log := newTestServer(Options{APIKey: key})
	h := s.Handler()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/version?token="+key, nil)
	req.Header.Set("X-API-Key", key)
	req.Header.Set("X-Request-ID", "log-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/nothing", nil)
	req.Header.Set("X-API-Key", key)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	out := log.String()
	want := `level=DEBUG msg=request request_id=log-1 method=GET path=/api/v1/version status=200 duration=`
	if !strings.Contains(out, want) {
		t.Errorf("log does not contain %q:\n%s", want, out)
	}
	if !strings.Contains(out, " size=") {
		t.Errorf("log has no size:\n%s", out)
	}
	if !strings.Contains(out, "level=INFO msg=request ") || !strings.Contains(out, "path=/api/v1/nothing status=404") {
		t.Errorf("a 404 is not logged at info level:\n%s", out)
	}
	if strings.Contains(out, key) {
		t.Errorf("the API key is in the log:\n%s", out)
	}
}

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   gen.ErrorCode
	}{
		{fmt.Errorf("add: %w", engine.ErrInvalidInput), http.StatusBadRequest, gen.ErrorCodeInvalidInput},
		{fmt.Errorf("add: %w", service.ErrInvalidPath), http.StatusBadRequest, gen.ErrorCodeInvalidPath},
		{fmt.Errorf("get: %w", engine.ErrNotFound), http.StatusNotFound, gen.ErrorCodeNotFound},
		{fmt.Errorf("%w: %w", errFolderNotFound, fs.ErrNotExist), http.StatusNotFound, gen.ErrorCodeNotFound},
		{fmt.Errorf("add: %w", engine.ErrAlreadyExists), http.StatusConflict, gen.ErrorCodeAlreadyExists},
		{fmt.Errorf("pause: %w", service.ErrNotRestored), http.StatusConflict, gen.ErrorCodeNotRestored},
		{fmt.Errorf("pause: %w", service.ErrRemovePending), http.StatusConflict, gen.ErrorCodeRemovePending},
		{fmt.Errorf("pause: %w", engine.ErrUnavailable), http.StatusServiceUnavailable, gen.ErrorCodeEngineUnavailable},
		{fmt.Errorf("list: %w", service.ErrShuttingDown), http.StatusServiceUnavailable, gen.ErrorCodeShuttingDown},
		{&http.MaxBytesError{Limit: 1}, http.StatusRequestEntityTooLarge, gen.ErrorCodeRequestTooLarge},
		{errNotImplemented, http.StatusNotImplemented, gen.ErrorCodeNotImplemented},
		{errors.New("disk on fire"), http.StatusInternalServerError, gen.ErrorCodeInternal},
		{fmt.Errorf("store: %w", engine.ErrClosed), http.StatusInternalServerError, gen.ErrorCodeInternal},
	} {
		got := classify(tc.err)
		if got.status != tc.status || got.code != tc.code {
			t.Errorf("classify(%v) = %d %s, want %d %s", tc.err, got.status, got.code, tc.status, tc.code)
		}
	}
}

// failServer fails GetVersion with an error the client may not see.
type failServer struct {
	*Server
}

func (failServer) GetVersion(context.Context, gen.GetVersionRequestObject) (gen.GetVersionResponseObject, error) {
	return nil, errors.New("database at /volume1/secret is locked")
}

func TestInternalErrorHidesDetails(t *testing.T) {
	c := newContract(t)
	s, log := newTestServer(Options{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/version", nil)
	req.Header.Set("X-API-Key", testAPIKey)
	req.Header.Set("X-Request-ID", "fail-1")
	rec := c.serve(t, s.handler(failServer{s}), req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	body, _ := io.ReadAll(rec.Body)
	if strings.Contains(string(body), "secret") {
		t.Errorf("the response shows the details: %s", body)
	}
	if want := `level=ERROR msg="request failed" request_id=fail-1 method=GET path=/api/v1/version error="database at /volume1/secret is locked"`; !strings.Contains(log.String(), want) {
		t.Errorf("log does not contain %q:\n%s", want, log)
	}
}

func TestHTTPServerTimeouts(t *testing.T) {
	srv := NewServer(Options{APIKey: testAPIKey}).HTTPServer(":8090")
	if srv.Addr != ":8090" || srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 60*time.Second ||
		srv.WriteTimeout != 30*time.Second || srv.IdleTimeout != 120*time.Second {
		t.Errorf("server = addr %q, timeouts %v %v %v %v; want :8090, 5s 60s 30s 120s",
			srv.Addr, srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
	if srv.Handler == nil || srv.ErrorLog == nil {
		t.Error("server has no handler or no error log")
	}
}
