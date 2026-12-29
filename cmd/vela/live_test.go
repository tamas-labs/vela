//go:build integration

package main

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
)

// TestLiveSwitchEngine runs the daemon with a torrent on anacrolix, then on a
// real qBittorrent (scripts/qbt-test.sh make test-qbt), then on anacrolix
// and qBittorrent again: only the configuration changes, and the torrent is
// there each time.
func TestLiveSwitchEngine(t *testing.T) {
	address, password := os.Getenv("VELA_QBT_URL"), os.Getenv("VELA_QBT_PASSWORD")
	if address == "" {
		t.Skip("VELA_QBT_URL is not set; run scripts/qbt-test.sh make test-qbt")
	}
	vars := testEnv(t, map[string]string{
		"VELA_LOG_LEVEL":            "debug",
		"VELA_QBITTORRENT_URL":      address,
		"VELA_QBITTORRENT_USERNAME": os.Getenv("VELA_QBT_USERNAME"),
		"VELA_QBITTORRENT_PASSWORD": password,
	})
	request := func(method, path, body string, wantStatus int, v any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+vars["VELA_LISTEN_ADDR"]+"/api/v1"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-Key", testAPIKey)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("%s %s: %v", method, path, err)
			return
		}
		defer res.Body.Close() //nolint:errcheck // test
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != wantStatus {
			t.Errorf("%s %s = %d %s, want %d", method, path, res.StatusCode, b, wantStatus)
			return
		}
		if v != nil {
			if err := json.Unmarshal(b, v); err != nil {
				t.Errorf("%s %s: %v", method, path, err)
			}
		}
	}
	hash := enginetest.Hash("live switch engine")
	runWith := func(name string, while func()) {
		t.Helper()
		env := maps.Clone(vars)
		env["VELA_ENGINE"] = name
		_, stderr, err := runUntilListening(t, nil, env, func() {
			while()
			var stats gen.Stats
			request(http.MethodGet, "/stats", "", http.StatusOK, &stats)
			if stats.Engine.Name != name || !strings.HasPrefix(stats.Engine.Version, "v") || stats.Engine.Warning != nil {
				t.Errorf("engine of the stats = %+v, want %s with its version and no warning", stats.Engine, name)
			}
		})
		if err != nil {
			t.Fatalf("run() with %s error = %v\n%s", name, err, stderr)
		}
		if strings.Contains(stderr, password) {
			t.Errorf("the password is in the log of %s", name)
		}
	}
	isThere := func() {
		t.Helper()
		var list []gen.Torrent
		request(http.MethodGet, "/torrents", "", http.StatusOK, &list)
		if len(list) != 1 || list[0].Id != hash.String() || list[0].State != gen.TorrentStateMetadata {
			t.Errorf("torrents = %+v, want the one added, waiting for its metadata", list)
		}
	}

	runWith("anacrolix", func() {
		request(http.MethodPost, "/torrents", `{"magnet":"`+enginetest.Magnet(hash, "")+`"}`, http.StatusCreated, nil)
		isThere()
	})
	runWith("qbittorrent", isThere)
	// qBittorrent runs on, and holds its port and the torrent.
	vars["VELA_PEER_PORT"] = strconv.Itoa(freePort(t))
	runWith("anacrolix", isThere)
	runWith("qbittorrent", func() {
		isThere()
		request(http.MethodDelete, "/torrents/"+hash.String(), "", http.StatusNoContent, nil)
	})
}
