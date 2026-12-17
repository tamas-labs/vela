package qbt

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewInvalidURL(t *testing.T) {
	for _, u := range []string{
		"",
		"127.0.0.1:8081",
		"ftp://127.0.0.1:8081",
		"http://",
		"http://vela:" + testPassword + "@127.0.0.1:8081",
		"http://127.0.0.1:8081/?x=1",
		"http://[::1",
	} {
		_, err := New(Options{URL: u})
		if err == nil {
			t.Errorf("New(%q) error = nil, want an error", u)
			continue
		}
		checkNoSecrets(t, "the error", err.Error())
	}
}

func TestNewURLPath(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:8081", "http://127.0.0.1:8081/"} {
		c, err := New(Options{URL: u})
		if err != nil {
			t.Fatalf("New(%q) error = %v", u, err)
		}
		if got, want := c.base.JoinPath("app/version").String(), "http://127.0.0.1:8081/api/v2/app/version"; got != want {
			t.Errorf("New(%q): URL of app/version = %s, want %s", u, got, want)
		}
	}
}

func TestOptionsLogValue(t *testing.T) {
	var buf strings.Builder
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "opts", Options{URL: "http://127.0.0.1:8081", Username: testUser, Password: testPassword})
	if !strings.Contains(buf.String(), "opts.Password=set") {
		t.Errorf("log line = %s, want opts.Password=set", buf.String())
	}
	checkNoSecrets(t, "the log line", buf.String())
}

func TestConnect(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy login %v", legacy), func(t *testing.T) {
			f := newFake(t)
			f.legacyLogin = legacy
			c := newClient(t, f)
			v, err := c.Connect(t.Context())
			if err != nil {
				t.Fatalf("Connect error = %v", err)
			}
			if v != (Versions{App: "v5.3.1", WebAPI: "2.11.4"}) {
				t.Errorf("Connect = %+v, want v5.3.1 and 2.11.4", v)
			}
			if n := f.loginCount(); n != 1 {
				t.Errorf("logins = %d, want 1", n)
			}
		})
	}
}

func TestConnectWebAPIVersion(t *testing.T) {
	tests := []struct {
		version string
		ok      bool
	}{
		{"2.11.0", true},
		{"2.11", true},
		{"2.11.4", true},
		{"2.12.1", true},
		{"3.0", true},
		{"2.10.5", false},
		{"2.8.19", false},
		{"1.99.99", false},
		{"", false},
		{"v2.11", false},
		{"2.11.0.1", false},
		{"2.-1", false},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			f := newFake(t)
			f.handle("app/webapiVersion", textHandler(tt.version))
			_, err := newClient(t, f).Connect(t.Context())
			if tt.ok && err != nil {
				t.Errorf("Connect error = %v, want nil", err)
			}
			if !tt.ok && !errors.Is(err, ErrUnsupportedVersion) {
				t.Errorf("Connect error = %v, want ErrUnsupportedVersion", err)
			}
		})
	}
}

func TestLoginRefused(t *testing.T) {
	tests := []struct {
		name   string
		legacy bool
		banned bool
		want   error
	}{
		{"wrong password", false, false, ErrLoginFailed},
		{"wrong password before 5.2", true, false, ErrLoginFailed},
		{"banned", false, true, ErrBanned},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.legacyLogin, f.banned = tt.legacy, tt.banned
			c := newClient(t, f)
			c.password = "wrong" // the test login is right
			now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
			c.now = func() time.Time { return now }

			_, err := c.Connect(t.Context())
			if !errors.Is(err, tt.want) {
				t.Fatalf("Connect error = %v, want %v", err, tt.want)
			}
			checkNoSecrets(t, "the error", err.Error())

			// Until the wait is over, no login reaches qBittorrent.
			now = now.Add(firstLoginWait - time.Second)
			if _, err := c.Version(t.Context()); !errors.Is(err, tt.want) {
				t.Errorf("Version during the wait error = %v, want %v", err, tt.want)
			}
			if n := f.loginCount(); n != 1 {
				t.Errorf("logins during the wait = %d, want 1", n)
			}

			// After it, the client tries again, and the next wait is
			// twice as long.
			now = now.Add(2 * time.Second)
			if _, err := c.Version(t.Context()); !errors.Is(err, tt.want) {
				t.Errorf("Version after the wait error = %v, want %v", err, tt.want)
			}
			if n := f.loginCount(); n != 2 {
				t.Errorf("logins after the wait = %d, want 2", n)
			}
			if got, want := c.retryAt.Sub(now), 2*firstLoginWait; got != want {
				t.Errorf("second wait = %s, want %s", got, want)
			}

			// A right password after the wait logs in, and the waits
			// start over.
			c.password, f.banned = testPassword, false
			now = now.Add(2 * firstLoginWait)
			if _, err := c.Version(t.Context()); err != nil {
				t.Fatalf("Version with the right password error = %v", err)
			}
			if c.failures != 0 || !c.retryAt.IsZero() {
				t.Errorf("after a login: failures = %d, retryAt = %v; want 0 and zero", c.failures, c.retryAt)
			}
		})
	}
}

func TestLoginWaitLimit(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f)
	c.password = "wrong"
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	for range 40 {
		_, _ = c.Version(t.Context())
		now = c.retryAt
	}
	_, _ = c.Version(t.Context())
	if got := c.retryAt.Sub(now); got != maxLoginWait {
		t.Errorf("wait after many failures = %s, want %s", got, maxLoginWait)
	}
}

func TestQBittorrentDownIsNoFailedLogin(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f)
	f.srv.Close()
	if _, err := c.Connect(t.Context()); err == nil {
		t.Fatal("Connect to a stopped qBittorrent error = nil, want an error")
	}
	if c.failures != 0 || !c.retryAt.IsZero() {
		t.Errorf("failures = %d, retryAt = %v; want 0 and zero: the next call may try at once", c.failures, c.retryAt)
	}
}

func TestRelogin(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/info", fileHandler(t, "torrents_info.json"))
	c := newClient(t, f)
	if _, err := c.Torrents(t.Context(), InfoFilter{}); err != nil {
		t.Fatal(err)
	}
	f.expire()
	list, err := c.Torrents(t.Context(), InfoFilter{})
	if err != nil {
		t.Fatalf("Torrents after the session expired error = %v", err)
	}
	if len(list) != 2 {
		t.Errorf("Torrents = %d torrents, want 2", len(list))
	}
	if n := f.loginCount(); n != 2 {
		t.Errorf("logins = %d, want 2", n)
	}
	if n := f.callCount("torrents/info"); n != 3 {
		t.Errorf("torrents/info calls = %d, want 3 (one, then the expired one and its repeat)", n)
	}
}

func TestReloginOnce(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/info", statusHandler(http.StatusForbidden, "Forbidden"))
	c := newClient(t, f)
	_, err := c.Torrents(t.Context(), InfoFilter{})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusForbidden {
		t.Fatalf("Torrents error = %v, want a StatusError with 403", err)
	}
	if n := f.loginCount(); n != 2 {
		t.Errorf("logins = %d, want 2: the first one and one again", n)
	}
	if n := f.callCount("torrents/info"); n != 2 {
		t.Errorf("torrents/info calls = %d, want 2", n)
	}
}

func TestConcurrentRelogin(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/info", fileHandler(t, "torrents_info.json"))
	c := newClient(t, f)
	if _, err := c.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.expire()

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, err := c.Torrents(t.Context(), InfoFilter{})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("Torrents error = %v", err)
		}
	}
	if n := f.loginCount(); n != 2 {
		t.Errorf("logins = %d, want 2: the calls that found the session expired log in once", n)
	}
}

func TestLogout(t *testing.T) {
	f := newFake(t)
	c := newClient(t, f)
	if err := c.Logout(t.Context()); err != nil {
		t.Fatalf("Logout before a login error = %v", err)
	}
	if n := f.callCount("auth/logout"); n != 0 {
		t.Errorf("auth/logout calls before a login = %d, want 0", n)
	}
	if _, err := c.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.Logout(t.Context()); err != nil {
		t.Fatalf("Logout error = %v", err)
	}
	if n := f.callCount("auth/logout"); n != 1 {
		t.Errorf("auth/logout calls = %d, want 1", n)
	}
	if _, err := c.Version(t.Context()); err != nil {
		t.Fatalf("Version after Logout error = %v", err)
	}
	if n := f.loginCount(); n != 2 {
		t.Errorf("logins = %d, want 2: the call after Logout logs in again", n)
	}
}

func TestTimeout(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/info", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	c := newClient(t, f)
	c.http.Timeout = 50 * time.Millisecond
	_, err := c.Torrents(t.Context(), InfoFilter{})
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Errorf("Torrents error = %v, want a timeout", err)
	}
}

func TestStatusError(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/files", statusHandler(http.StatusNotFound, "Not Found"))
	f.handle("torrents/info", statusHandler(http.StatusInternalServerError, "line one\nline two "+strings.Repeat("x", 500)))
	c := newClient(t, f)

	_, err := c.Files(t.Context(), hashA())
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("Files of an unknown torrent error = %v, want ErrNotFound", err)
	}

	_, err = c.Torrents(t.Context(), InfoFilter{})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusInternalServerError {
		t.Fatalf("Torrents error = %v, want a StatusError with 500", err)
	}
	if !strings.HasPrefix(se.Message, "line one line two x") || len(se.Message) > maxErrorMessage+len("…") {
		t.Errorf("Message = %q, want the start of the reply on one line, at most %d bytes", se.Message, maxErrorMessage)
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotAdded) || errors.Is(err, ErrInvalidTorrent) {
		t.Errorf("a 500 matches a sentinel error: %v", err)
	}
}

func TestReplyTooLarge(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/info", fileHandler(t, "torrents_info.json"))
	f.handle("torrents/export", textHandler(strings.Repeat("d", 101)))
	f.handle("app/version", textHandler(strings.Repeat("5", maxTextReply+1)))
	c := newClient(t, f)
	c.maxJSON, c.maxTorrent = 100, 100

	if _, err := c.Torrents(t.Context(), InfoFilter{}); !errors.Is(err, ErrReplyTooLarge) {
		t.Errorf("Torrents error = %v, want ErrReplyTooLarge", err)
	}
	if _, err := c.Export(t.Context(), hashA()); !errors.Is(err, ErrReplyTooLarge) {
		t.Errorf("Export error = %v, want ErrReplyTooLarge", err)
	}
	if _, err := c.Version(t.Context()); !errors.Is(err, ErrReplyTooLarge) {
		t.Errorf("Version error = %v, want ErrReplyTooLarge", err)
	}

	// A reply of exactly the limit is read whole.
	f.handle("torrents/export", textHandler(strings.Repeat("d", 100)))
	if data, err := c.Export(t.Context(), hashA()); err != nil || len(data) != 100 {
		t.Errorf("Export of 100 bytes = %d bytes, %v; want 100 bytes", len(data), err)
	}
}

func TestNoSecretsInErrors(t *testing.T) {
	f := newFake(t)
	f.handle("torrents/info", statusHandler(http.StatusInternalServerError, "boom"))
	c := newClient(t, f)
	var errs []error

	_, err := c.Torrents(t.Context(), InfoFilter{})
	errs = append(errs, err)

	f.expire()
	f.handle("torrents/info", statusHandler(http.StatusForbidden, "Forbidden"))
	_, err = c.Torrents(t.Context(), InfoFilter{})
	errs = append(errs, err)

	c.password = testPassword + "-wrong"
	f.expire()
	_, err = c.Version(t.Context())
	errs = append(errs, err)

	f.srv.Close()
	c.password = testPassword
	c.retryAt = time.Time{}
	_, err = c.Version(t.Context())
	errs = append(errs, err)

	for _, err := range errs {
		if err == nil {
			t.Fatal("an error is nil, want each call to fail")
		}
		checkNoSecrets(t, "the error", err.Error())
	}
}
