package qbt

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testUser     = "vela"
	testPassword = "Correct-Horse-Battery-Staple-42"
	// sidPrefix starts every session cookie of the fake, so a test can
	// look for any of them in the logs.
	sidPrefix = "fake-sid-"
)

// fakeQBT is a qBittorrent WebUI API for the tests. It checks the method, the
// login and the session cookie as qBittorrent does, and answers the other
// methods with the handlers a test sets.
type fakeQBT struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex
	// legacyLogin answers logins as qBittorrent before 5.2: 200 with "Ok."
	// or "Fails.", instead of 204 or 401.
	legacyLogin bool
	// banned answers every login with 403.
	banned  bool
	session string // the valid session cookie; empty: none
	nextSID int
	logins  int      // login requests, failed ones included
	calls   []string // the API methods called, logins excluded
	// requests are the HTTP method and path of every request.
	requests []string
	// handlers answer the methods, after the session check.
	handlers map[string]http.HandlerFunc
}

// newFake starts a fake qBittorrent with the version methods answered as by
// qBittorrent 5.3.1.
func newFake(t *testing.T) *fakeQBT {
	t.Helper()
	f := &fakeQBT{t: t, handlers: map[string]http.HandlerFunc{
		"app/version":       textHandler("v5.3.1"),
		"app/webapiVersion": textHandler("2.11.4"),
	}}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

// handle sets the handler of an API method.
func (f *fakeQBT) handle(method string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = h
}

// expire ends the session, as qBittorrent does after its session timeout.
func (f *fakeQBT) expire() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.session = ""
}

func (f *fakeQBT) loginCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logins
}

func (f *fakeQBT) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (f *fakeQBT) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method, ok := strings.CutPrefix(r.URL.Path, "/api/v2/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+method)
	f.mu.Unlock()
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if method == "auth/login" {
		f.login(w, r)
		return
	}

	f.mu.Lock()
	cookie, err := r.Cookie("QBT_SID_8081")
	valid := err == nil && f.session != "" && cookie.Value == f.session
	f.calls = append(f.calls, method)
	h := f.handlers[method]
	f.mu.Unlock()
	if !valid {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if method == "auth/logout" {
		f.expire()
		return
	}
	if h == nil {
		http.NotFound(w, r)
		return
	}
	h(w, r)
}

func (f *fakeQBT) login(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logins++
	if f.banned {
		http.Error(w, "Your IP address has been banned after too many failed authentication attempts.", http.StatusForbidden)
		return
	}
	if r.PostFormValue("username") != testUser || r.PostFormValue("password") != testPassword {
		if f.legacyLogin {
			_, _ = fmt.Fprint(w, "Fails.")
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	f.nextSID++
	f.session = fmt.Sprintf("%s%d", sidPrefix, f.nextSID)
	http.SetCookie(w, &http.Cookie{Name: "QBT_SID_8081", Value: f.session, Path: "/", HttpOnly: true})
	if f.legacyLogin {
		_, _ = fmt.Fprint(w, "Ok.")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// textHandler answers with text.
func textHandler(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, text) }
}

// fileHandler answers with a file of testdata, as JSON.
func fileHandler(t *testing.T, name string) http.HandlerFunc {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}
}

// statusHandler answers with a status and text.
func statusHandler(code int, text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, text, code) }
}

// syncBuffer is a bytes.Buffer safe for concurrent use, for the log.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newClient returns a client of f with the test login, logging at debug
// level. When the test ends it checks that no log line holds the password
// or a session cookie.
func newClient(t *testing.T, f *fakeQBT) *Client {
	t.Helper()
	logs := &syncBuffer{}
	c, err := New(Options{
		URL:      f.srv.URL,
		Username: testUser,
		Password: testPassword,
		Timeout:  5 * time.Second,
		Logger:   slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { checkNoSecrets(t, "the log", logs.String()) })
	return c
}

// checkNoSecrets fails the test if text holds the password or a session
// cookie.
func checkNoSecrets(t *testing.T, what, text string) {
	t.Helper()
	if strings.Contains(text, testPassword) {
		t.Errorf("%s holds the password: %s", what, text)
	}
	if strings.Contains(text, sidPrefix) {
		t.Errorf("%s holds a session cookie: %s", what, text)
	}
}
