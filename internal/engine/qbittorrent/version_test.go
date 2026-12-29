package qbittorrent

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

func TestVersionWarning(t *testing.T) {
	for version, want := range map[string]string{
		"v5.2.2":                    "",
		"v5.3.2":                    "",
		"5.3.2":                     "",
		"v5.10.0":                   "",
		"v6.0.0":                    "",
		"v5.2.2.1":                  "",
		"v5.2.1":                    "older than 5.2.2",
		"v5.0.4":                    "older than 5.2.2",
		"v4.6.7":                    "older than 5.2.2",
		"v5.4.0beta1":               "pre-release",
		"v5.4.0rc1":                 "pre-release",
		"v5.4.0alpha1":              "pre-release",
		"v5.2.0rc2":                 "pre-release",
		"":                          "unknown version",
		"nightly":                   "unknown version",
		"v5.3":                      "unknown version",
		"v99999999999999999999.0.0": "unknown version",
	} {
		got := versionWarning(version)
		if (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("versionWarning(%q) = %q, want %q", version, got, want)
		}
	}
}

// TestInfo starts the engine on a version that nCore does not accept, then
// restarts qBittorrent twice, the second time as a good version: the log warns
// once.
func TestInfo(t *testing.T) {
	f, opts := newFake(t)
	logger, logs := testLogger()
	opts.Logger = logger
	serve := func(version string) {
		f.setHook(func(method string, w http.ResponseWriter, _ *http.Request) bool {
			if method == "app/version" {
				_, _ = io.WriteString(w, version)
			}
			return method == "app/version"
		})
	}
	serve("v5.4.0rc1")
	e := startFakeEngine(t, opts)
	old := engine.Info{Name: "qbittorrent", Version: "v5.4.0rc1", Warning: "qBittorrent 5.4.0rc1 is a pre-release; nCore accepts stable versions only"}
	if got := e.Info(); got != old {
		t.Errorf("Info = %+v, want %+v", got, old)
	}

	f.setDown(true)
	waitAvailable(t, e, false)
	if got := e.Info(); got != old {
		t.Errorf("Info during an outage = %+v, want %+v", got, old)
	}
	f.setDown(false)
	f.restart()
	waitAvailable(t, e, true)

	serve("v5.4.0")
	f.setDown(true)
	waitAvailable(t, e, false)
	f.setDown(false)
	f.restart()
	want := engine.Info{Name: "qbittorrent", Version: "v5.4.0"}
	for deadline := time.Now().Add(10 * time.Second); e.Info() != want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("Info after an update = %+v, want %+v", e.Info(), want)
		}
	}
	_ = e.Close() // nothing writes to the log after it
	if n := strings.Count(logs.String(), "should not be used"); n != 1 || !strings.Contains(logs.String(), "level=WARN msg=\"this version of qbittorrent should not be used\" version=v5.4.0rc1") {
		t.Errorf("the log warns %d times, want once, of v5.4.0rc1:\n%s", n, logs)
	}
}
