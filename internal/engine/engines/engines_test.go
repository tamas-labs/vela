package engines

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/anacrolix"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

const testPassword = "secret-password-0123"

// testConfig is a configuration whose values all differ from the defaults.
func testConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	cfg := config.Defaults()
	cfg.DataDir = filepath.Join(root, "data")
	cfg.DownloadDir = filepath.Join(root, "downloads")
	cfg.PeerPort = 40123
	cfg.MaxConnsPerTorrent = 7
	cfg.DHT = false
	cfg.QBittorrent = config.QBittorrent{URL: "http://127.0.0.1:9", Username: "vela", Password: testPassword}
	return cfg
}

// TestNames checks that Engine.Info names an engine as the configuration does.
func TestNames(t *testing.T) {
	if qbittorrent.Name != config.EngineQBittorrent || anacrolix.Name != config.EngineAnacrolix {
		t.Errorf("the engines are named %s and %s, the configuration has %s and %s",
			qbittorrent.Name, anacrolix.Name, config.EngineQBittorrent, config.EngineAnacrolix)
	}
}

func TestNewAnacrolix(t *testing.T) {
	cfg := testConfig(t)
	cfg.Engine = config.EngineAnacrolix
	if err := os.Mkdir(cfg.DownloadDir, 0o750); err != nil {
		t.Fatal(err)
	}
	// A free port: only the test of the options needs a fixed one.
	opts := anacrolixOptions(cfg, Options{})
	if want := (anacrolix.Options{DataDir: cfg.DataDir, DownloadDir: cfg.DownloadDir, PeerPort: 40123, MaxConnsPerTorrent: 7}); !reflect.DeepEqual(opts, want) {
		t.Errorf("options = %+v, want %+v", opts, want)
	}
	cfg.PeerPort = 0
	eng, err := New(t.Context(), cfg, Options{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	if got := eng.Info().Name; got != config.EngineAnacrolix {
		t.Errorf("Info().Name = %s, want %s", got, config.EngineAnacrolix)
	}
	if _, ok := eng.(engine.Reconciler); ok {
		t.Error("the engine is a Reconciler, want the anacrolix one")
	}
}

// TestNewQBittorrent checks that New logs in at the URL of the configuration;
// the tests of package qbittorrent do the rest.
func TestNewQBittorrent(t *testing.T) {
	var username, password string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/login") {
			username, password = r.PostFormValue("username"), r.PostFormValue("password")
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	cfg := testConfig(t)
	cfg.QBittorrent.URL = srv.URL
	eng, err := New(t.Context(), cfg, Options{})
	if !errors.Is(err, qbt.ErrLoginFailed) || eng != nil {
		t.Fatalf("New() = %v, %v; want no engine and ErrLoginFailed", eng, err)
	}
	if strings.Contains(err.Error(), testPassword) {
		t.Errorf("the error %q has the password", err)
	}
	if username != "vela" || password != testPassword {
		t.Errorf("login with %q and %q, want those of the configuration", username, password)
	}

	got := qbittorrentOptions(cfg, Options{Tag: "vela-dev"})
	want := qbittorrent.Options{
		URL: srv.URL, Username: "vela", Password: testPassword, Tag: "vela-dev",
		Preferences: qbittorrent.PreferenceSettings{PeerPort: 40123, MaxConnsPerTorrent: 7, DownloadDir: cfg.DownloadDir},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("options = %+v, want %+v", got, want)
	}
}

func TestNewUnknown(t *testing.T) {
	cfg := testConfig(t)
	cfg.Engine = "transmission"
	if eng, err := New(t.Context(), cfg, Options{}); err == nil || eng != nil {
		t.Errorf("New() = %v, %v; want an error", eng, err)
	}
}
