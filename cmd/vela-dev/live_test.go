//go:build integration

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// TestLiveQBittorrent runs vela-dev on a real qBittorrent (scripts/qbt-test.sh
// make test-qbt): without -persist it leaves no torrent there, with it the
// torrent stays for the daemon, with the daemon's tag. The data of the torrent
// is on the disk from the start, so no peer is needed.
func TestLiveQBittorrent(t *testing.T) {
	address := os.Getenv("VELA_QBT_URL")
	if address == "" {
		t.Skip("VELA_QBT_URL is not set; run scripts/qbt-test.sh make test-qbt")
	}
	opts := qbt.Options{URL: address, Username: os.Getenv("VELA_QBT_USERNAME"), Password: os.Getenv("VELA_QBT_PASSWORD")}
	client, err := qbt.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Logout(context.Background()) }()

	const size = 100_000
	vars := testEnv(t, map[string]string{
		"VELA_QBITTORRENT_URL":      opts.URL,
		"VELA_QBITTORRENT_USERNAME": opts.Username,
		"VELA_QBITTORRENT_PASSWORD": opts.Password,
	})
	data, hash := enginetest.DataTorrent("vela-dev", enginetest.TorrentFile{Path: "data.bin", Size: size})
	file := filepath.Join(vars["VELA_DOWNLOAD_DIR"], "vela-dev", "data.bin")
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, enginetest.FileData("data.bin", size), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "vela-dev.torrent")
	if err := os.WriteFile(source, data, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		args []string
		tag  string // of the torrent afterwards; empty: it is gone
	}{
		{[]string{"-engine", "qbittorrent", "-interval", "50ms", source}, ""},
		{[]string{"-engine", "qbittorrent", "-interval", "50ms", "-persist", source}, qbittorrent.DefaultTag},
	} {
		stdout, stderr, done := start(t.Context(), tt.args, vars)
		waitOutput(t, stdout, stderr, done, "added ")
		list, err := client.Torrents(t.Context(), qbt.InfoFilter{Hashes: []engine.InfoHash{hash}})
		if err != nil {
			t.Fatal(err)
		}
		if want := map[bool]string{true: devTag, false: tt.tag}[tt.tag == ""]; len(list) == 1 && !list[0].HasTag(want) {
			t.Errorf("tags while vela-dev %v runs = %q, want %s", tt.args, list[0].Tags, want)
		}
		if err := wait(t, done, time.Minute, stdout, stderr); err != nil {
			t.Fatalf("run(%v) error = %v\nstdout:\n%s\nstderr:\n%s", tt.args, err, stdout, stderr)
		}
		if list, err = client.Torrents(t.Context(), qbt.InfoFilter{Hashes: []engine.InfoHash{hash}}); err != nil {
			t.Fatal(err)
		}
		if tt.tag == "" && len(list) != 0 {
			t.Errorf("after vela-dev %v qBittorrent has %+v, want nothing", tt.args, list)
		}
		if tt.tag != "" && (len(list) != 1 || !list[0].HasTag(tt.tag)) {
			t.Errorf("after vela-dev %v qBittorrent has %+v, want the torrent with the tag %s", tt.args, list, tt.tag)
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("the file after vela-dev %v: %v, want it kept", tt.args, err)
		}
	}
	if err := client.Delete(t.Context(), false, hash); err != nil {
		t.Error(err)
	}
}
