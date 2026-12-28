//go:build integration

package qbittorrent

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/anacrolix"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
	"github.com/tamas-labs/vela/internal/service"
)

// waitLive polls Get until ok accepts the status.
func waitLive(t *testing.T, e *Engine, hash engine.InfoHash, what string, ok func(engine.Status) bool) engine.Status {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second) // see TestLiveMagnet
	for {
		st, err := e.Get(t.Context(), hash)
		if err != nil {
			t.Fatalf("Get error = %v", err)
		}
		if ok(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the torrent is not %s in time: %+v", what, st)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func seeding(st engine.Status) bool { return st.State == engine.StateSeeding }

// liveData is a torrent of one directory with its data.
func liveData(t *testing.T, name, dir string) (torrent []byte, hash engine.InfoHash, file string) {
	t.Helper()
	const size = 100_000
	torrent, hash = enginetest.DataTorrent(name, enginetest.TorrentFile{Path: "data.bin", Size: size})
	file = filepath.Join(dir, name, "data.bin")
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, enginetest.FileData("data.bin", size), 0o600); err != nil {
		t.Fatal(err)
	}
	return torrent, hash, file
}

func TestLiveAddOptions(t *testing.T) {
	t.Parallel()
	e, c, opts := newLiveEngine(t)
	dir := t.TempDir()
	data, hash := enginetest.Torrent("options.bin", 1000)
	if _, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: dir}); err != nil {
		t.Fatalf("Add error = %v", err)
	}
	list, err := c.Torrents(t.Context(), qbt.InfoFilter{Hashes: []engine.InfoHash{hash}})
	if err != nil || len(list) != 1 {
		t.Fatalf("Torrents = %+v, %v; want the torrent", list, err)
	}
	if got := list[0]; !got.HasTag(opts.Tag) || got.SavePath != dir {
		t.Errorf("Tags, SavePath = %q, %q; want %q, %q", got.Tags, got.SavePath, opts.Tag, dir)
	}

	// Another engine did not add it, so for it the torrent is a foreign one.
	other, _, _ := newLiveEngine(t)
	if _, err := other.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: dir}); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Errorf("Add of a torrent of another engine: error = %v, want ErrAlreadyExists", err)
	}
	if list, err := other.List(t.Context()); err != nil || len(list) != 0 {
		t.Errorf("List = %+v, %v; want no torrent of another engine", list, err)
	}
	if st, err := e.Get(t.Context(), hash); err != nil || st.State != engine.StateDownloading {
		t.Errorf("the torrent after the refused Add = %+v, %v; want it unchanged", st, err)
	}
}

// TestLiveVerify checks the data of a torrent that is complete, was damaged,
// and whose files are gone.
func TestLiveVerify(t *testing.T) {
	t.Parallel()
	e, _, _ := newLiveEngine(t)
	ctx := t.Context()
	verify := func(hash engine.InfoHash) {
		t.Helper()
		if err := e.Verify(ctx, hash); err != nil {
			t.Fatalf("Verify error = %v", err)
		}
		st, err := e.Get(ctx, hash)
		if err != nil || st.State == engine.StateSeeding || st.State == engine.StateError {
			t.Errorf("status right after Verify = %+v, %v; want it checking, without an error", st, err)
		}
	}
	dir := t.TempDir()
	data, hash, file := liveData(t, "verify", dir)
	if _, err := e.Add(ctx, engine.AddRequest{Torrent: data, SavePath: dir, Completed: true}); err != nil {
		t.Fatalf("Add error = %v", err)
	}
	waitLive(t, e, hash, "seeding", seeding)

	verify(hash)
	waitLive(t, e, hash, "seeding again after a check of good data", seeding)

	content, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(content)
	damaged[0] ^= 0xff
	if err := os.WriteFile(file, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	verify(hash)
	time.Sleep(defaultSettleTime)
	waitLive(t, e, hash, "downloading the damaged piece", func(st engine.Status) bool {
		return st.State == engine.StateDownloading && st.BytesCompleted > 0 && st.BytesCompleted < st.Size
	})

	// Stopped by an error, then the files come back: after the check the
	// torrent goes on by itself.
	goneDir := t.TempDir()
	data, hash, file = liveData(t, "gone", goneDir)
	if err := os.Rename(file, file+".away"); err != nil {
		t.Fatal(err)
	}
	st, err := e.Add(ctx, engine.AddRequest{Torrent: data, SavePath: goneDir, Completed: true})
	if err != nil || st.State != engine.StateError {
		t.Fatalf("Add without the files = %+v, %v; want StateError", st, err)
	}
	if err := os.Rename(file+".away", file); err != nil {
		t.Fatal(err)
	}
	verify(hash)
	waitLive(t, e, hash, "seeding after the error", seeding)
}

// TestLivePausedComplete restores a complete torrent paused: it is checked,
// so its progress is right, and stays paused.
func TestLivePausedComplete(t *testing.T) {
	t.Parallel()
	e, _, _ := newLiveEngine(t)
	dir := t.TempDir()
	data, hash, _ := liveData(t, "paused", dir)
	st, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: dir, Completed: true, Paused: true})
	if err != nil || st.State != engine.StatePaused {
		t.Fatalf("Add = %+v, %v; want it paused", st, err)
	}
	st = waitLive(t, e, hash, "checked", func(st engine.Status) bool { return st.Progress == 1 })
	if st.State != engine.StatePaused {
		t.Errorf("State after the check = %s, want %s", st.State, engine.StatePaused)
	}
	if err := e.Resume(t.Context(), hash); err != nil {
		t.Fatalf("Resume error = %v", err)
	}
	waitLive(t, e, hash, "seeding", seeding)
}

func TestLiveRemoveFiles(t *testing.T) {
	t.Parallel()
	e, _, _ := newLiveEngine(t)
	dir := t.TempDir()
	for _, deleteFiles := range []bool{false, true} {
		data, hash, file := liveData(t, fmt.Sprintf("remove-%v", deleteFiles), dir)
		if _, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: dir, Completed: true}); err != nil {
			t.Fatalf("Add error = %v", err)
		}
		waitLive(t, e, hash, "seeding", seeding)
		if err := e.Remove(t.Context(), hash, deleteFiles); err != nil {
			t.Fatalf("Remove error = %v", err)
		}
		gone := func() bool {
			_, err := os.Stat(filepath.Dir(file))
			return os.IsNotExist(err)
		}
		for deadline := time.Now().Add(10 * time.Second); deleteFiles && !gone() && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
		if gone() != deleteFiles {
			t.Errorf("Remove(deleteFiles=%v): the directory of the torrent is gone: %v", deleteFiles, gone())
		}
	}
}

// v2Torrents returns a .torrent with both the v1 and the v2 metadata of a
// small file, the v1 info hash and the ID qBittorrent gives it, and one with
// only the v2 metadata.
func v2Torrents(name string) (hybrid []byte, hash, id engine.InfoHash, v2Only []byte) {
	const size = 1000 // one block: its hash is the root of the piece tree
	content := enginetest.FileData(name, size)
	root := sha256.Sum256(content)
	piece := sha1.Sum(content)
	str := func(s string) string { return fmt.Sprintf("%d:%s", len(s), s) }
	head := "9:file treed" + str(name) + "d0:d6:lengthi1000e11:pieces root" + str(string(root[:])) + "eee"
	tail := "12:meta versioni2e4:name" + str(name) + "12:piece lengthi16384e"
	info := "d" + head + "6:lengthi1000e" + tail + "6:pieces" + str(string(piece[:])) + "e"
	v2 := sha256.Sum256([]byte(info))
	return []byte("d4:info" + info + "e"), sha1.Sum([]byte(info)), engine.InfoHash(v2[:20]),
		[]byte("d4:infod" + head + tail + "ee")
}

func TestLiveHybrid(t *testing.T) {
	t.Parallel()
	e, c, _ := newLiveEngine(t)
	ctx := t.Context()
	dir := t.TempDir()
	hybrid, hash, id, v2Only := v2Torrents("hybrid.bin")
	if _, err := e.Add(ctx, engine.AddRequest{Torrent: v2Only, SavePath: dir}); !errors.Is(err, engine.ErrInvalidInput) {
		t.Errorf("Add of a v2-only torrent: error = %v, want ErrInvalidInput", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "hybrid.bin"), enginetest.FileData("hybrid.bin", 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := e.Add(ctx, engine.AddRequest{Torrent: hybrid, SavePath: dir, Completed: true})
	if err != nil {
		t.Fatalf("Add of a hybrid torrent error = %v", err)
	}
	if st.InfoHash != hash {
		t.Errorf("InfoHash = %s, want the v1 hash %s", st.InfoHash, hash)
	}
	list, err := c.Torrents(ctx, qbt.InfoFilter{Hashes: []engine.InfoHash{id}})
	if err != nil || len(list) != 1 || list[0].InfohashV1 != hash.String() {
		t.Errorf("Torrents by the cut v2 hash = %+v, %v; want the torrent", list, err)
	}
	waitLive(t, e, hash, "seeding", seeding)
	if files, err := e.Files(ctx, hash); err != nil || len(files) != 1 {
		t.Errorf("Files = %+v, %v; want one file", files, err)
	}
	if mi, err := e.MetaInfo(ctx, hash); err != nil || len(mi) == 0 {
		t.Errorf("MetaInfo = %d bytes, %v; want the metainfo", len(mi), err)
	}
	other, _, _ := newLiveEngine(t)
	if _, err := other.Add(ctx, engine.AddRequest{Magnet: enginetest.Magnet(hash, ""), SavePath: dir}); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Errorf("Add of the v1 magnet link of a hybrid torrent that is there: error = %v, want ErrAlreadyExists", err)
	}
	if err := e.Remove(ctx, hash, true); err != nil {
		t.Errorf("Remove error = %v", err)
	}
}

// TestLiveGone removes a torrent in qBittorrent, behind the engine.
func TestLiveGone(t *testing.T) {
	t.Parallel()
	e, c, _ := newLiveEngine(t)
	ctx := t.Context()
	data, hash := enginetest.Torrent("gone.bin", 1000)
	if _, err := e.Add(ctx, engine.AddRequest{Torrent: data, SavePath: t.TempDir()}); err != nil {
		t.Fatalf("Add error = %v", err)
	}
	if err := c.Delete(ctx, false, hash); err != nil {
		t.Fatal(err)
	}
	st := waitLive(t, e, hash, "in error", func(st engine.Status) bool { return st.State == engine.StateError })
	if st.Error != errGone.Error() {
		t.Errorf("Error = %q, want %q", st.Error, errGone)
	}
	if err := e.Remove(ctx, hash, true); err != nil {
		t.Errorf("Remove error = %v; a torrent that is gone must be removable", err)
	}
}

// TestLiveReconcile restarts vela while qBittorrent keeps its torrents, after
// it lost them, after vela lost one, and with another download root.
func TestLiveReconcile(t *testing.T) {
	t.Parallel()
	_, c, opts := newLiveEngine(t) // for its cleanup
	d := newDaemonWith(t, opts)
	ctx := t.Context()
	d.start(10)
	full := func(tr service.Torrent) bool { return !tr.CompletedAt.IsZero() && tr.State == engine.StateSeeding }
	seeds, seedsHash, file := liveData(t, "seeds", d.root)
	paused, pausedHash, _ := liveData(t, "paused-seed", d.root)
	loads, loadsHash := enginetest.Torrent("loads.bin", 1000)
	magnet := enginetest.Hash("live reconcile")
	d.add(seeds, "", false)
	d.add(paused, "", false)
	d.add(loads, "", false)
	if _, err := d.svc.Add(ctx, service.Source{Magnet: enginetest.Magnet(magnet, "magnet")}, "", false); err != nil {
		t.Fatal(err)
	}
	d.wait(seedsHash, "complete", full)
	d.wait(pausedHash, "complete", full)
	if err := d.svc.Pause(ctx, pausedHash); err != nil {
		t.Fatal(err)
	}
	inQBT := func() map[string]qbt.Torrent {
		t.Helper()
		list, err := c.Torrents(ctx, qbt.InfoFilter{Tag: opts.Tag})
		if err != nil {
			t.Fatal(err)
		}
		byHash := map[string]qbt.Torrent{}
		for _, torrent := range list {
			byHash[torrent.InfohashV1] = torrent
		}
		return byHash
	}
	check := func(what string) {
		t.Helper()
		d.wait(seedsHash, what+": seeding", full)
		d.wait(pausedHash, what+": paused and complete", func(tr service.Torrent) bool {
			return tr.State == engine.StatePaused && tr.Progress == 1
		})
		d.waitState(loadsHash, engine.StateDownloading)
		d.waitState(magnet, engine.StateMetadata)
		if order := d.order(); !slices.Equal(order, []engine.InfoHash{seedsHash, pausedHash, loadsHash, magnet}) {
			t.Errorf("%s: order = %v", what, order)
		}
	}
	check("at first")
	before := inQBT()

	d.start(10)
	check("kept")
	d.wantLog("torrents reconciled", "kept=4", "added=0", "misplaced=0", "stopped=0")
	for hash, torrent := range inQBT() {
		if torrent.AddedOn != before[hash].AddedOn {
			t.Errorf("torrent %s was added again", hash)
		}
	}

	d.stop()
	for hash := range before {
		id, err := engine.ParseInfoHash(hash)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Delete(ctx, false, id); err != nil {
			t.Fatal(err)
		}
	}
	d.start(10)
	check("lost")
	d.wantLog("torrents reconciled", "kept=0", "added=4", "misplaced=0", "stopped=0")

	d.stop()
	if err := d.db.DeleteTorrent(ctx, loadsHash); err != nil {
		t.Fatal(err)
	}
	d.start(10)
	d.wantLog("torrents reconciled", "kept=3", "added=0", "misplaced=0", "stopped=1")
	stopped := func(hash engine.InfoHash) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); phases[inQBT()[hash.String()].State] != phaseStopped; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("torrent %s is not stopped in time: %+v", hash, inQBT()[hash.String()])
			}
		}
	}
	stopped(loadsHash)

	d.root = t.TempDir()
	d.start(10)
	d.wantLog("torrents reconciled", "misplaced=3", "stopped=1")
	d.waitState(seedsHash, engine.StateError)
	stopped(seedsHash)
	if err := d.svc.Remove(ctx, seedsHash, true); err != nil {
		t.Errorf("Remove error = %v", err)
	}
	time.Sleep(time.Second) // qBittorrent would delete them in the background
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the files in the other directory: %v, want them kept", err)
	}
}

// TestLivePreferences changes values by hand, as in the WebUI: the next start
// of the engine restores and logs them.
func TestLivePreferences(t *testing.T) {
	_, c, opts := newLiveEngine(t)
	ctx := t.Context()
	prefs, err := c.Preferences(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range preferences(opts.Preferences) {
		if _, ok := prefs[p.key]; !ok {
			t.Errorf("qbittorrent does not have the preference %s", p.key)
		}
	}

	if err := c.SetPreferences(ctx, map[string]any{"queueing_enabled": true, "listen_port": opts.Preferences.PeerPort + 1}); err != nil {
		t.Fatal(err)
	}
	if on, err := c.AltSpeedMode(ctx); err != nil {
		t.Fatal(err)
	} else if !on {
		if err := c.ToggleAltSpeedMode(ctx); err != nil {
			t.Fatal(err)
		}
	}
	logger, logs := testLogger()
	opts.Logger = logger
	e, err := New(ctx, opts)
	if err != nil {
		t.Fatalf("New error = %v", err)
	}
	if err := e.Close(); err != nil {
		t.Errorf("Close error = %v", err)
	}
	if prefs, err = c.Preferences(ctx); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("false %d", opts.Preferences.PeerPort)
	if got := string(prefs["queueing_enabled"]) + " " + string(prefs["listen_port"]); got != want {
		t.Errorf("queueing_enabled, listen_port = %s; want %s", got, want)
	}
	if on, err := c.AltSpeedMode(ctx); err != nil || on {
		t.Errorf("AltSpeedMode = %v, %v; want it off", on, err)
	}
	for _, key := range []string{"queueing_enabled", "listen_port"} {
		if !strings.Contains(logs.String(), key) {
			t.Errorf("the log does not name %s:\n%s", key, logs)
		}
	}
	if strings.Contains(logs.String(), opts.Password) {
		t.Error("the log has the password")
	}
}

// TestLiveClient calls the methods of the client the engine does not use yet.
func TestLiveClient(t *testing.T) {
	t.Parallel()
	e, c, _ := newLiveEngine(t)
	ctx := t.Context()
	data, hash := enginetest.Torrent("client.bin", 1000)
	data = append([]byte("d8:announce26:http://127.0.0.1:9/announc"), data[1:]...)
	if _, err := e.Add(ctx, engine.AddRequest{Torrent: data, SavePath: t.TempDir()}); err != nil {
		t.Fatalf("Add error = %v", err)
	}
	trackers, err := c.Trackers(ctx, hash)
	if err != nil {
		t.Fatalf("Trackers error = %v", err)
	}
	found := false
	for _, tr := range trackers {
		found = found || tr.URL == "http://127.0.0.1:9/announc"
	}
	if !found {
		t.Errorf("Trackers = %+v, want the one of the torrent", trackers)
	}
	full, err := c.MainData(ctx, 0)
	if err != nil || !full.FullUpdate {
		t.Fatalf("MainData(0) = %+v, %v; want a full update", full, err)
	}
	var torrent qbt.Torrent
	if err := full.Torrents[hash.String()].ApplyTo(&torrent); err != nil || torrent.Name != "client.bin" {
		t.Errorf("the torrent in MainData = %+v, %v; want client.bin", torrent, err)
	}
	if next, err := c.MainData(ctx, full.RID); err != nil || next.FullUpdate {
		t.Errorf("MainData(%d) = %+v, %v; want only the changes", full.RID, next, err)
	}
}

// TestLiveTrackerRefuses adds a torrent whose tracker refuses it, and one
// whose tracker takes it.
func TestLiveTrackerRefuses(t *testing.T) {
	t.Parallel()
	e, _, _ := newLiveEngine(t)
	ctx := t.Context()
	// track adds a torrent with a tracker that gives reply. libtorrent asks
	// a tracker on this machine only at the path /announce.
	track := func(name, reply string) engine.InfoHash {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, reply)
		}))
		t.Cleanup(srv.Close)
		announce := srv.URL + "/announce"
		data, hash := enginetest.Torrent(name, 1000)
		data = append(fmt.Appendf(nil, "d8:announce%d:%s", len(announce), announce), data[1:]...)
		if _, err := e.Add(ctx, engine.AddRequest{Torrent: data, SavePath: t.TempDir()}); err != nil {
			t.Fatalf("Add error = %v", err)
		}
		return hash
	}
	fine := track("tracker-fine.bin", "d8:intervali1800e5:peers0:e")
	refused := track("tracker-refuses.bin", "d14:failure reason18:client not allowede")
	st := waitLive(t, e, refused, "refused", func(st engine.Status) bool { return st.TrackerMessage != "" })
	if st.TrackerMessage != "client not allowed" || st.State != engine.StateDownloading {
		t.Errorf("status = %+v, want the message of the tracker, still downloading", st)
	}
	if st, err := e.Get(ctx, fine); err != nil || st.TrackerMessage != "" {
		t.Errorf("the torrent of the working tracker = %+v, %v; want no message", st, err)
	}
}

// seedMagnet seeds the torrent, whose data is under dir, on 127.0.0.1 with
// the other engine, and returns a magnet link that names it as a peer.
func seedMagnet(t *testing.T, torrent []byte, dir string) string {
	t.Helper()
	seeder, err := anacrolix.New(t.Context(), anacrolix.Options{
		DataDir:            t.TempDir(),
		DownloadDir:        t.TempDir(),
		ListenHost:         "127.0.0.1",
		MaxConnsPerTorrent: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seeder.Close() })
	st, err := seeder.Add(t.Context(), engine.AddRequest{Torrent: torrent, SavePath: dir})
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); st.State != engine.StateSeeding; {
		if time.Now().After(deadline) {
			t.Fatalf("the seeder does not seed: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
		if st, err = seeder.Get(t.Context(), st.InfoHash); err != nil {
			t.Fatal(err)
		}
	}
	return fmt.Sprintf("%s&x.pe=127.0.0.1:%d", enginetest.Magnet(st.InfoHash, "from the link"), seeder.Port())
}

// waitRunning waits for the metadata of a magnet link, and then until the
// state qBittorrent reports counts: the torrent must go on by itself.
func waitRunning(t *testing.T, e *Engine, hash engine.InfoHash) engine.Status {
	t.Helper()
	waitLive(t, e, hash, "past the metadata", func(st engine.Status) bool { return st.Size > 0 })
	time.Sleep(defaultSettleTime + time.Second)
	return waitLive(t, e, hash, "running", func(st engine.Status) bool {
		return st.State == engine.StateDownloading || st.State == engine.StateSeeding
	})
}

// TestLiveMagnet gets magnet links from a peer on this machine. Only one test
// waits for the data: if the only peer disconnects after the metadata,
// qBittorrent returns to it after a minute.
func TestLiveMagnet(t *testing.T) {
	t.Parallel()
	files := []enginetest.TorrentFile{{Path: "a.bin", Size: 1 << 17}, {Path: "b.bin", Size: 1 << 17}}
	// add seeds a torrent and adds its magnet link with the request.
	add := func(t *testing.T, name string, req engine.AddRequest) (*Engine, engine.InfoHash) {
		t.Helper()
		e, _, _ := newLiveEngine(t)
		seedDir := t.TempDir()
		data, hash := enginetest.DataTorrent(name, files...)
		if err := os.MkdirAll(filepath.Join(seedDir, name), 0o750); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(seedDir, name, f.Path), enginetest.FileData(f.Path, f.Size), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		req.Magnet = seedMagnet(t, data, seedDir)
		st, err := e.Add(t.Context(), req)
		if err != nil {
			t.Fatalf("Add error = %v", err)
		}
		if st.Name != "from the link" {
			t.Errorf("Name = %q, want that of the link", st.Name)
		}
		return e, hash
	}

	t.Run("plain", func(t *testing.T) {
		t.Parallel()
		e, hash := add(t, "magnet-plain", engine.AddRequest{SavePath: t.TempDir()})
		st := waitLive(t, e, hash, "seeding", seeding)
		if st.Name != "magnet-plain" || st.Size != 1<<18 {
			t.Errorf("Name, Size = %q, %d; want those of the metadata", st.Name, st.Size)
		}
	})
	t.Run("skip", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		e, hash := add(t, "magnet-skip", engine.AddRequest{SavePath: dir, SkipFiles: []int{0, 7}})
		if st := waitRunning(t, e, hash); st.Size != 1<<17 {
			t.Errorf("Size = %d, want that of the selected file", st.Size)
		}
		if _, err := os.Stat(filepath.Join(dir, "magnet-skip", "a.bin")); !os.IsNotExist(err) {
			t.Errorf("the skipped file: Stat error = %v, want it not there", err)
		}
	})
	t.Run("completed", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		e, hash := add(t, "magnet-completed", engine.AddRequest{SavePath: dir, Completed: true})
		st := waitLive(t, e, hash, "in error", func(st engine.Status) bool { return st.State == engine.StateError })
		if !strings.HasPrefix(st.Error, engine.ErrFilesMissing.Error()) || st.BytesCompleted != 0 {
			t.Errorf("Error, BytesCompleted = %q, %d; want missing files and nothing downloaded", st.Error, st.BytesCompleted)
		}
		if _, err := os.Stat(filepath.Join(dir, "magnet-completed")); !os.IsNotExist(err) {
			t.Errorf("the directory of the torrent: Stat error = %v, want it not there", err)
		}
		if err := e.Resume(t.Context(), hash); err != nil {
			t.Fatalf("Resume error = %v", err)
		}
		waitRunning(t, e, hash)
	})
	// qBittorrent gives the torrent another ID once it knows the v2 hash.
	t.Run("hybrid", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newLiveEngine(t)
		seedDir := t.TempDir()
		data, hash, _, _ := v2Torrents("magnet-hybrid.bin")
		if err := os.WriteFile(filepath.Join(seedDir, "magnet-hybrid.bin"), enginetest.FileData("magnet-hybrid.bin", 1000), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Add(t.Context(), engine.AddRequest{Magnet: seedMagnet(t, data, seedDir), SavePath: t.TempDir()}); err != nil {
			t.Fatalf("Add error = %v", err)
		}
		waitRunning(t, e, hash)
		if err := e.Pause(t.Context(), hash); err != nil {
			t.Fatalf("Pause error = %v", err)
		}
		if files, err := e.Files(t.Context(), hash); err != nil || len(files) != 1 {
			t.Errorf("Files = %+v, %v; want one file", files, err)
		}
	})
}
