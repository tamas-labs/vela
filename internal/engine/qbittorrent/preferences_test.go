package qbittorrent

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

const testPassword = "Correct-Horse-Battery-Staple-42"

// settings are the configuration of the tests: the defaults of vela.
func settings() PreferenceSettings {
	return PreferenceSettings{PeerPort: 51413, MaxConnsPerTorrent: 25, DHT: true, DownloadDir: "/volume1/downloads"}
}

// prefsServer is a qBittorrent that answers the login and the preferences.
// Like qBittorrent, setPreferences ignores the keys it does not have, and
// those in refuse.
type prefsServer struct {
	mu     sync.Mutex
	prefs  map[string]any
	refuse map[string]bool
	sets   []map[string]any // the values of each setPreferences call
	fail   bool             // answer app/preferences with 500
}

// newPrefsServer starts a server whose preferences are want, the values vela
// needs, changed by change, and with extra keys vela does not touch.
func newPrefsServer(t *testing.T, s PreferenceSettings, change func(map[string]any)) (*prefsServer, *qbt.Client) {
	t.Helper()
	ps := &prefsServer{prefs: map[string]any{
		"locale":          "en",
		"web_ui_port":     8081,
		"web_ui_username": "vela",
		"max_ratio":       -1,
	}, refuse: map[string]bool{}}
	for _, p := range preferences(s) {
		ps.prefs[p.key] = p.value
	}
	if change != nil {
		change(ps.prefs)
	}
	srv := httptest.NewServer(ps)
	t.Cleanup(srv.Close)
	c, err := qbt.New(qbt.Options{URL: srv.URL, Username: "vela", Password: testPassword})
	if err != nil {
		t.Fatal(err)
	}
	return ps, c
}

func (ps *prefsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	switch r.URL.Path {
	case "/api/v2/auth/login":
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "s", Path: "/"})
		w.WriteHeader(http.StatusNoContent)
	case "/api/v2/app/preferences":
		if ps.fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(ps.prefs)
	case "/api/v2/app/setPreferences":
		var set map[string]any
		if err := json.Unmarshal([]byte(r.PostFormValue("json")), &set); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ps.sets = append(ps.sets, set)
		for k, v := range set {
			if _, known := ps.prefs[k]; known && !ps.refuse[k] {
				ps.prefs[k] = v
			}
		}
	default:
		http.NotFound(w, r)
	}
}

func (ps *prefsServer) setCalls() []map[string]any {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.sets
}

// testLogger logs at debug level into a buffer.
func testLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

func TestPreferencesTable(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range preferences(settings()) {
		if seen[p.key] {
			t.Errorf("preference %s is in the table twice", p.key)
		}
		seen[p.key] = true
		if p.why == "" {
			t.Errorf("preference %s says not why vela needs it", p.key)
		}
		if _, err := json.Marshal(p.value); err != nil {
			t.Errorf("preference %s: value %v does not marshal: %v", p.key, p.value, err)
		}
		if strings.Contains(p.key, "password") {
			t.Errorf("preference %s holds a password; vela enforces none", p.key)
		}
	}
}

func TestEnforcePreferencesChanges(t *testing.T) {
	ps, c := newPrefsServer(t, settings(), func(prefs map[string]any) {
		prefs["queueing_enabled"] = true                      // the nCore pitfall
		prefs["listen_port"] = 6881                           // changed in the WebUI
		prefs["scan_dirs"] = map[string]any{"/volume1/w": 1}  // a watched folder
		prefs["save_path"] = "/volume1/downloads/"            // the same path
		prefs["max_connec"] = 100.0                           // the same number
		prefs["web_ui_address"] = "*"                         // every address
		prefs["torrent_content_layout"] = "Subfolder"         // other paths
		prefs["bypass_local_auth"] = true                     // no login from 127.0.0.1
		prefs["max_inactive_seeding_time_enabled"] = true     // a seed limit
		prefs["web_ui_password"] = "never-in-a-log-or-a-call" // not readable in reality
	})
	logger, logs := testLogger()
	if err := enforcePreferences(t.Context(), c, settings(), logger); err != nil {
		t.Fatalf("enforcePreferences error = %v", err)
	}

	sets := ps.setCalls()
	if len(sets) != 1 {
		t.Fatalf("setPreferences calls = %d, want 1", len(sets))
	}
	want := map[string]any{
		"queueing_enabled":                  false,
		"listen_port":                       51413.0,
		"scan_dirs":                         map[string]any{},
		"web_ui_address":                    "127.0.0.1",
		"torrent_content_layout":            "Original",
		"bypass_local_auth":                 false,
		"max_inactive_seeding_time_enabled": false,
	}
	if !reflect.DeepEqual(sets[0], want) {
		t.Errorf("setPreferences got\n%v\nwant only the keys that differ\n%v", sets[0], want)
	}

	out := logs.String()
	for key := range want {
		if !strings.Contains(out, "key="+key) {
			t.Errorf("the log does not name %s:\n%s", key, out)
		}
	}
	for _, s := range []string{"old=6881 new=51413", `old="{\"/volume1/w\":1}"`, `old="\"*\"" new=127.0.0.1`} {
		if !strings.Contains(out, s) {
			t.Errorf("the log lacks %s:\n%s", s, out)
		}
	}
	for _, s := range []string{"did not take", "does not report", "never-in-a-log", testPassword} {
		if strings.Contains(out, s) {
			t.Errorf("the log holds %q:\n%s", s, out)
		}
	}

	// Once enforced, a second run changes nothing.
	logger, logs = testLogger()
	if err := enforcePreferences(t.Context(), c, settings(), logger); err != nil {
		t.Fatal(err)
	}
	if n := len(ps.setCalls()); n != 1 {
		t.Errorf("setPreferences calls after the second run = %d, want still 1", n)
	}
	if logs.Len() != 0 {
		t.Errorf("the second run logged:\n%s", logs)
	}
}

func TestEnforcePreferencesNothingToChange(t *testing.T) {
	ps, c := newPrefsServer(t, settings(), nil)
	logger, logs := testLogger()
	if err := enforcePreferences(t.Context(), c, settings(), logger); err != nil {
		t.Fatal(err)
	}
	if n := len(ps.setCalls()); n != 0 {
		t.Errorf("setPreferences calls = %d, want 0", n)
	}
	if logs.Len() != 0 {
		t.Errorf("logged:\n%s", logs)
	}
}

func TestEnforcePreferencesFromConfig(t *testing.T) {
	s := PreferenceSettings{PeerPort: 6000, MaxConnsPerTorrent: 10, DHT: false, DownloadDir: "/data/dl/"}
	ps, c := newPrefsServer(t, settings(), nil)
	logger, _ := testLogger()
	if err := enforcePreferences(t.Context(), c, s, logger); err != nil {
		t.Fatal(err)
	}
	sets := ps.setCalls()
	if len(sets) != 1 {
		t.Fatalf("setPreferences calls = %d, want 1", len(sets))
	}
	want := map[string]any{"listen_port": 6000.0, "max_connec_per_torrent": 10.0, "dht": false, "save_path": "/data/dl"}
	if !reflect.DeepEqual(sets[0], want) {
		t.Errorf("setPreferences got %v, want %v", sets[0], want)
	}
}

func TestEnforcePreferencesUnknownKey(t *testing.T) {
	ps, c := newPrefsServer(t, settings(), func(prefs map[string]any) {
		delete(prefs, "add_stopped_enabled") // a version without the key
		prefs["queueing_enabled"] = true
	})
	logger, logs := testLogger()
	if err := enforcePreferences(t.Context(), c, settings(), logger); err != nil {
		t.Fatal(err)
	}
	sets := ps.setCalls()
	if len(sets) != 1 || !reflect.DeepEqual(sets[0], map[string]any{"queueing_enabled": false}) {
		t.Errorf("setPreferences calls = %v, want one with queueing_enabled only", sets)
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "does not report") || !strings.Contains(out, "key=add_stopped_enabled") {
		t.Errorf("no warning names the unknown key:\n%s", out)
	}
}

func TestEnforcePreferencesNotTaken(t *testing.T) {
	ps, c := newPrefsServer(t, settings(), func(prefs map[string]any) {
		prefs["listen_port"] = 6881
		prefs["upnp"] = true
	})
	ps.refuse["listen_port"] = true
	logger, logs := testLogger()
	if err := enforcePreferences(t.Context(), c, settings(), logger); err != nil {
		t.Fatalf("enforcePreferences error = %v, want nil: the engine starts anyway", err)
	}
	out := logs.String()
	if !strings.Contains(out, "did not take") || !strings.Contains(out, "key=listen_port") || !strings.Contains(out, "got=6881") {
		t.Errorf("no warning names the preference not taken:\n%s", out)
	}
	for line := range strings.Lines(out) {
		if strings.Contains(line, "did not take") && strings.Contains(line, "key=upnp") {
			t.Errorf("a warning names upnp, which was taken: %s", line)
		}
	}
}

func TestEnforcePreferencesReadError(t *testing.T) {
	ps, c := newPrefsServer(t, settings(), nil)
	ps.fail = true
	logger, _ := testLogger()
	err := enforcePreferences(t.Context(), c, settings(), logger)
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("enforcePreferences error = %v, want the HTTP 500", err)
	}
	if n := len(ps.setCalls()); n != 0 {
		t.Errorf("setPreferences calls = %d, want 0", n)
	}
}

func TestPreferenceEqual(t *testing.T) {
	tests := []struct {
		p    preference
		raw  string
		want bool
	}{
		{preference{value: 100}, "100", true},
		{preference{value: 100}, "100.0", true},
		{preference{value: 100}, "99", false},
		{preference{value: false}, "false", true},
		{preference{value: false}, "0", false},
		{preference{value: "Original"}, `"Original"`, true},
		{preference{value: map[string]any{}}, "{}", true},
		{preference{value: map[string]any{}}, `{"/a":0}`, false},
		{preference{value: "/volume1/downloads", path: true}, `"/volume1/downloads/"`, true},
		{preference{value: "/volume1/downloads", path: true}, `"/volume1/downloads/x"`, false},
		{preference{value: "/volume1/downloads", path: true}, `1`, false},
		{preference{value: true}, `not json`, false},
	}
	for _, tt := range tests {
		if got := tt.p.equal(json.RawMessage(tt.raw)); got != tt.want {
			t.Errorf("equal(%v, %s) = %v, want %v", tt.p.value, tt.raw, got, tt.want)
		}
	}
}

func TestLogged(t *testing.T) {
	if got := logged("web_ui_password", json.RawMessage(`"secret"`)); got != "(hidden)" {
		t.Errorf("logged password = %q, want (hidden)", got)
	}
	long := json.RawMessage(`"` + strings.Repeat("x", 300) + `"`)
	if got := logged("save_path", long); len(got) > maxLoggedValue+len("…") {
		t.Errorf("logged long value = %d bytes, want at most %d", len(got), maxLoggedValue)
	}
}
