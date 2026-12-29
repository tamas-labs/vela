//go:build integration

package qbittorrent

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// The tests of this file need a real qBittorrent, which scripts/qbt-test.sh
// starts: scripts/qbt-test.sh make test-qbt. They change its preferences, so
// TestLivePreferences does not run in parallel with the others.

// liveOptions are the options for the qBittorrent of the environment. The
// test is skipped if there is none.
func liveOptions(t *testing.T) Options {
	t.Helper()
	address := os.Getenv("VELA_QBT_URL")
	if address == "" {
		t.Skip("VELA_QBT_URL is not set; run scripts/qbt-test.sh make test-qbt")
	}
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	webPort, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return Options{
		URL:      address,
		Username: os.Getenv("VELA_QBT_USERNAME"),
		Password: os.Getenv("VELA_QBT_PASSWORD"),
		// No other test, nor a torrent of someone else, has this tag.
		Tag: "vela-test-" + strings.ToLower(rand.Text()),
		Preferences: PreferenceSettings{
			// The same for every test, but not for two qBittorrents.
			PeerPort:           webPort%30000 + 30000,
			MaxConnsPerTorrent: 25,
			DownloadDir:        os.TempDir(), // the same for tests that run in parallel
		},
		Logger: slog.New(slog.NewTextHandler(t.Output(), nil)),
	}
}

// liveClient is a client of its own, to look behind the engine.
func liveClient(t *testing.T, opts Options) *qbt.Client {
	t.Helper()
	c, err := qbt.New(opts.clientOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Logout(context.Background()) })
	return c
}

// newLiveEngine starts an engine. At the end of the test its torrents are
// deleted with their files, those of a closed engine too.
func newLiveEngine(t *testing.T) (*Engine, *qbt.Client, Options) {
	t.Helper()
	opts := liveOptions(t)
	// The first call decides when the directories of the test are deleted:
	// after the torrents, which could still write there.
	t.TempDir()
	c := liveClient(t, opts)
	t.Cleanup(func() {
		ctx := context.Background()
		list, err := c.Torrents(ctx, qbt.InfoFilter{Tag: opts.Tag})
		if err != nil {
			t.Errorf("listing the torrents of the test: %v", err)
		}
		for _, torrent := range list {
			id, err := engine.ParseInfoHash(torrent.Hash)
			if err == nil {
				err = c.Delete(ctx, true, id)
			}
			if err != nil {
				t.Errorf("deleting torrent %s of the test: %v", torrent.Hash, err)
			}
		}
	})
	e, err := New(t.Context(), opts)
	if err != nil {
		t.Fatalf("New error = %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e, c, opts
}

func TestLiveContract(t *testing.T) {
	t.Parallel()
	enginetest.Run(t, func(t *testing.T) engine.Engine {
		e, _, _ := newLiveEngine(t)
		return e
	})
}
