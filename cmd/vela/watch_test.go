package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeDaemon answers POST /api/v1/watch/rescan with status and body, and
// records the API key it got.
func fakeDaemon(t *testing.T, status int, body string) (addr string, key func() string) {
	t.Helper()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/watch/rescan" {
			t.Errorf("request %s %s, want POST /api/v1/watch/rescan", r.Method, r.URL.Path)
		}
		got = r.Header.Get("X-API-Key")
		if body != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), func() string { return got }
}

func TestWatchRescan(t *testing.T) {
	addr, key := fakeDaemon(t, http.StatusAccepted, "")
	vars := testEnv(t, map[string]string{"VELA_LISTEN_ADDR": addr})
	stdout, _, err := runCommand(t, vars, "watch", "rescan")
	if err != nil {
		t.Fatalf("watch rescan error = %v", err)
	}
	if !strings.Contains(stdout, "rescan started") {
		t.Errorf("stdout = %q, want the rescan started", stdout)
	}
	if got := key(); got != testAPIKey {
		t.Errorf("API key sent = %q, want %q", got, testAPIKey)
	}
}

// TestWatchRescanKeyFromDatabase checks that the key comes from the
// database as vela apikey show prints it, when the config has none.
func TestWatchRescanKeyFromDatabase(t *testing.T) {
	addr, key := fakeDaemon(t, http.StatusAccepted, "")
	vars := generatedKeyEnv(t)
	vars["VELA_LISTEN_ADDR"] = addr
	if err := os.Mkdir(vars["VELA_DATA_DIR"], 0o750); err != nil {
		t.Fatal(err)
	}
	want := showKey(t, vars)
	if _, _, err := runCommand(t, vars, "watch", "-config", "", "rescan"); err != nil {
		t.Fatalf("watch rescan error = %v", err)
	}
	if got := key(); got != want {
		t.Errorf("API key sent = %q, want the one of the database %q", got, want)
	}

	// Without a database there is no key to send.
	vars = generatedKeyEnv(t)
	vars["VELA_LISTEN_ADDR"] = addr
	if _, _, err := runCommand(t, vars, "watch", "rescan"); err == nil || !strings.Contains(err.Error(), "does not exist; start the daemon once") {
		t.Errorf("watch rescan without a DataDir: error = %v, want one about the missing DataDir", err)
	}
}

func TestWatchRescanErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			"off", http.StatusConflict, `{"error":{"code":"watch_disabled","message":"the watch folder is off"}}`,
			"watch rescan: the watch folder is off; turn it on with WatchFolder.Enabled",
		},
		{
			"wrong key", http.StatusUnauthorized, `{"error":{"code":"unauthorized","message":"missing or wrong API key"}}`,
			"refused the API key; is it running with this config?",
		},
		{
			"shutting down", http.StatusServiceUnavailable, `{"error":{"code":"shutting_down","message":"the daemon is shutting down"}}`,
			"the daemon answered 503 Service Unavailable: the daemon is shutting down",
		},
		{"not the API", http.StatusNotFound, "<html>nope</html>", "the daemon answered 404 Not Found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, _ := fakeDaemon(t, tc.status, tc.body)
			stdout, _, err := runCommand(t, testEnv(t, map[string]string{"VELA_LISTEN_ADDR": addr}), "watch", "rescan")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("watch rescan error = %v, want one containing %q", err, tc.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
		})
	}
}

func TestWatchRescanNotRunning(t *testing.T) {
	addr := "127.0.0.1:" + strconv.Itoa(freePort(t))
	_, _, err := runCommand(t, testEnv(t, map[string]string{"VELA_LISTEN_ADDR": addr}), "watch", "rescan")
	if err == nil || !strings.Contains(err.Error(), "cannot reach the daemon at "+addr+"; is it running") {
		t.Errorf("watch rescan error = %v, want one that the daemon is not running", err)
	}
}

func TestWatchUsageErrors(t *testing.T) {
	vars := testEnv(t, nil)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"watch"}, "missing command, want rescan"},
		{[]string{"watch", "scan"}, `unknown command "scan"`},
		{[]string{"watch", "rescan", "now"}, `watch rescan: unexpected arguments: ["now"]`},
		{[]string{"watch", "-nope", "rescan"}, "flag provided but not defined: -nope"},
		{[]string{"watch", "rescan", "-nope"}, "flag provided but not defined: -nope"},
		{[]string{"watch", "-config", "/nonexistent/vela.yaml", "rescan"}, "config: open config file"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			stdout, _, err := runCommand(t, vars, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one containing %q", err, tc.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing", stdout)
			}
		})
	}
	_, stderr, err := runCommand(t, vars, "watch", "-help")
	if !errors.Is(err, flag.ErrHelp) || !strings.Contains(stderr, "vela watch rescan") || !strings.Contains(stderr, "-config file") {
		t.Errorf("watch -help: error %v, stderr %q; want ErrHelp and the usage", err, stderr)
	}
	_, stderr, err = runCommand(t, vars, "-help")
	if !errors.Is(err, flag.ErrHelp) || !strings.Contains(stderr, "vela watch rescan") {
		t.Errorf("-help: error %v, stderr %q; want ErrHelp and the watch command", err, stderr)
	}
}

func TestDaemonAddr(t *testing.T) {
	for listen, want := range map[string]string{
		":8090":          "127.0.0.1:8090",
		"0.0.0.0:8090":   "127.0.0.1:8090",
		"[::]:8090":      "[::1]:8090",
		"127.0.0.1:9000": "127.0.0.1:9000",
		"nas.local:8090": "nas.local:8090",
		"[fe80::1]:80":   "[fe80::1]:80",
	} {
		if got := daemonAddr(listen); got != want {
			t.Errorf("daemonAddr(%q) = %q, want %q", listen, got, want)
		}
	}
}

// TestRunWatchFolder runs the daemon with the watch folder on: vela watch
// rescan reaches it, and the events are served. Off, the rescan is refused.
func TestRunWatchFolder(t *testing.T) {
	vars := testEnv(t, map[string]string{"VELA_WATCH_FOLDER_ENABLED": "true"})
	var rescanErr error
	var status int
	var events string
	_, stderr, err := runUntilListening(t, nil, vars, func() {
		_, _, rescanErr = runCommand(t, vars, "watch", "rescan")
		status, events = getWithKey(t, vars, "/api/v1/watch/events")
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if rescanErr != nil {
		t.Errorf("watch rescan error = %v", rescanErr)
	}
	if status != http.StatusOK || strings.TrimSpace(events) != "[]" {
		t.Errorf("GET /api/v1/watch/events = %d %s, want 200 []", status, events)
	}
	for _, want := range []string{"config.WatchFolder.Enabled=true", `msg="watch folder on"`, "component=watch"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("log has no %q:\n%s", want, stderr)
		}
	}

	vars = testEnv(t, nil)
	_, _, err = runUntilListening(t, nil, vars, func() {
		_, _, rescanErr = runCommand(t, vars, "watch", "rescan")
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if rescanErr == nil || !strings.Contains(rescanErr.Error(), "the watch folder is off") {
		t.Errorf("watch rescan with the watch folder off: error = %v", rescanErr)
	}
}

// getWithKey sends GET path to the daemon with the API key and returns the
// status and body.
func getWithKey(t *testing.T, vars map[string]string, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+vars["VELA_LISTEN_ADDR"]+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", testAPIKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Errorf("GET %s: %v", path, err)
		return 0, ""
	}
	defer res.Body.Close() //nolint:errcheck // test
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// failingWatcher is a watch folder whose Close fails: the shutdown goes on
// with the service.
type failingWatcher struct{ servicePart }

func (p failingWatcher) Close(ctx context.Context) error {
	_ = p.servicePart.Close(ctx)
	return errors.New("did not stop")
}

func TestShutdownWatchFolderFails(t *testing.T) {
	srv, wat, svc, eng, db, order := newParts()
	err := shutdown(srv, failingWatcher{wat}, svc, eng, db, slog.New(slog.DiscardHandler), time.Minute, time.Hour)
	if err == nil || err.Error() != "watch folder: did not stop" {
		t.Errorf("shutdown() error = %v, want the watch folder's", err)
	}
	if got, want := strings.Join(order(), ","), "http server,watch folder,service,torrent client,database"; got != want {
		t.Errorf("closed %s, want %s", got, want)
	}
}
