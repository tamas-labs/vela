package qbittorrent

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// TestContract runs the contract on a qBittorrent in memory; with a real one
// it is TestLiveContract.
func TestContract(t *testing.T) {
	enginetest.Run(t, func(t *testing.T) engine.Engine {
		e, _ := newFakeEngine(t)
		return e
	})
}

func add(t *testing.T, e *Engine, req engine.AddRequest) engine.Status {
	t.Helper()
	if req.SavePath == "" {
		req.SavePath = t.TempDir()
	}
	st, err := e.Add(t.Context(), req)
	if err != nil {
		t.Fatalf("Add error = %v", err)
	}
	return st
}

// waitStatus polls Get until ok accepts the status.
func waitStatus(t *testing.T, e *Engine, hash engine.InfoHash, what string, ok func(engine.Status) bool) engine.Status {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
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
	}
}

func TestNew(t *testing.T) {
	t.Run("invalid tag", func(t *testing.T) {
		_, opts := newFake(t)
		for _, tag := range []string{"a,b", " a", "a "} {
			opts.Tag = tag
			if _, err := New(t.Context(), opts); err == nil {
				t.Errorf("New with the tag %q: no error", tag)
			}
		}
	})
	t.Run("old qbittorrent", func(t *testing.T) {
		f, opts := newFake(t)
		f.setHook(func(method string, w http.ResponseWriter, _ *http.Request) bool {
			if method != "app/webapiVersion" {
				return false
			}
			_, _ = w.Write([]byte("2.10.4"))
			return true
		})
		if _, err := New(t.Context(), opts); !errors.Is(err, qbt.ErrUnsupportedVersion) {
			t.Errorf("New error = %v, want ErrUnsupportedVersion", err)
		}
	})
	t.Run("preferences", func(t *testing.T) {
		f, opts := newFake(t)
		f.failOn("app/preferences", http.StatusInternalServerError)
		if _, err := New(t.Context(), opts); err == nil {
			t.Error("New without the preferences: no error")
		}
	})
	t.Run("password not logged", func(t *testing.T) {
		_, opts := newFake(t)
		logger, logs := testLogger()
		logger.Info("options", "engine", opts)
		if strings.Contains(logs.String(), testPassword) || !strings.Contains(logs.String(), opts.URL) {
			t.Errorf("log = %s, want the URL and no password", logs)
		}
	})
}

// TestClose checks that Close logs out and leaves the torrents alone.
func TestClose(t *testing.T) {
	f, opts := newFake(t)
	e := startFakeEngine(t, opts)
	data, _ := enginetest.Torrent("close.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	f.takeCalls()
	loggedOut := 0
	f.setHook(func(method string, _ http.ResponseWriter, _ *http.Request) bool {
		if method == "auth/logout" {
			loggedOut++
		}
		return false
	})
	for range 2 {
		if err := e.Close(); err != nil {
			t.Errorf("Close error = %v", err)
		}
	}
	if calls := f.takeCalls(); len(calls) != 0 || loggedOut != 1 || f.count() != 1 {
		t.Errorf("Close called %v, logged out %d times, left %d torrents; want only one logout", calls, loggedOut, f.count())
	}
}

// TestAddDuplicate checks that a torrent the engine has is refused without
// a request, and one of someone else is refused and left alone.
func TestAddDuplicate(t *testing.T) {
	f, opts := newFake(t)
	e := startFakeEngine(t, opts)
	data, hash := enginetest.Torrent("dup.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	f.takeCalls()
	if _, err := e.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: "/x"}); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Errorf("Add again: error = %v, want ErrAlreadyExists", err)
	}
	if calls := f.takeCalls(); len(calls) != 0 {
		t.Errorf("Add again called %v, want no request", calls)
	}

	opts.Tag = "other"
	other := startFakeEngine(t, opts)
	if _, err := other.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: "/x"}); !errors.Is(err, engine.ErrAlreadyExists) {
		t.Errorf("Add of a foreign torrent: error = %v, want ErrAlreadyExists", err)
	}
	if _, err := other.Get(t.Context(), hash); !errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Get of a foreign torrent: error = %v, want ErrNotFound", err)
	}
	if f.count() != 1 {
		t.Errorf("qbittorrent has %d torrents, want the foreign one still there", f.count())
	}
}

// TestAddFails checks that a failed Add leaves nothing behind: neither in
// the engine nor in qBittorrent.
func TestAddFails(t *testing.T) {
	data, hash := enginetest.MultiFileTorrent("fail", enginetest.TorrentFile{Path: "a", Size: 10}, enginetest.TorrentFile{Path: "b", Size: 10})
	req := engine.AddRequest{Torrent: data, SavePath: "/x", SkipFiles: []int{1}}
	check := func(t *testing.T, f *fakeQBT, e *Engine, want error) {
		t.Helper()
		_, err := e.Add(t.Context(), req)
		if err == nil || (want != nil && !errors.Is(err, want)) {
			t.Errorf("Add error = %v, want %v", err, want)
		}
		if want == nil && (errors.Is(err, engine.ErrAlreadyExists) || errors.Is(err, engine.ErrInvalidInput)) {
			t.Errorf("Add error = %v, want no error of the caller", err)
		}
		if f.count() != 0 {
			t.Errorf("qbittorrent has %d torrents after a failed Add, want none", f.count())
		}
		f.setHook(nil)
		if _, err := e.Get(t.Context(), hash); !errors.Is(err, engine.ErrNotFound) {
			t.Errorf("Get after a failed Add: error = %v, want ErrNotFound", err)
		}
		if _, err := e.Add(t.Context(), req); err != nil {
			t.Errorf("Add after a failed one: error = %v", err)
		}
	}
	for name, tt := range map[string]struct {
		method string
		code   int
		want   error
	}{
		"invalid for qbittorrent": {"torrents/add", http.StatusUnsupportedMediaType, engine.ErrInvalidInput},
		"refused, not there":      {"torrents/add", http.StatusConflict, qbt.ErrNotAdded},
		"server error":            {"torrents/add", http.StatusInternalServerError, nil},
		"no files":                {"torrents/files", http.StatusInternalServerError, nil},
		"no priority":             {"torrents/filePrio", http.StatusConflict, nil},
		"no start":                {"torrents/start", http.StatusInternalServerError, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e, f := newFakeEngine(t)
			f.failOn(tt.method, tt.code)
			check(t, f, e, tt.want)
		})
	}

	// qBittorrent adds the torrent, but the caller gives up before the
	// answer: it is taken out again.
	t.Run("no answer", func(t *testing.T) {
		e, f := newFakeEngine(t)
		ctx, cancel := context.WithCancel(t.Context())
		f.setHook(func(method string, w http.ResponseWriter, r *http.Request) bool {
			if method != "torrents/add" {
				return false
			}
			f.add(w, r)
			cancel()
			<-r.Context().Done()
			return true
		})
		if _, err := e.Add(ctx, req); !errors.Is(err, context.Canceled) {
			t.Errorf("Add error = %v, want context.Canceled", err)
		}
		if f.count() != 0 {
			t.Errorf("qbittorrent has %d torrents, want none", f.count())
		}
	})
}

// TestAddOrder checks that a torrent with files to skip starts only once
// they are skipped.
func TestAddOrder(t *testing.T) {
	e, f := newFakeEngine(t)
	f.takeCalls()
	data, hash := enginetest.MultiFileTorrent("order", enginetest.TorrentFile{Path: "a", Size: 10}, enginetest.TorrentFile{Path: "b", Size: 30})
	f.setHook(func(method string, _ http.ResponseWriter, _ *http.Request) bool {
		if method == "torrents/filePrio" && !f.torrents[0].stopped {
			t.Error("the torrent runs before its files are skipped")
		}
		return false
	})
	if st := add(t, e, engine.AddRequest{Torrent: data, SkipFiles: []int{1}}); st.Size != 10 || st.State != engine.StateDownloading {
		t.Errorf("Add = %+v, want 10 bytes, downloading", st)
	}
	want := []string{"torrents/add", "torrents/info", "torrents/files", "torrents/filePrio", "torrents/start"}
	if calls := f.takeCalls(); !slices.Equal(calls, want) {
		t.Errorf("Add called %v, want %v", calls, want)
	}
	f.change(t, hash, func(ft *fakeTorrent) {
		if ft.stopped || ft.tags != DefaultTag {
			t.Errorf("stopped, tags = %v, %q; want it running with the tag %q", ft.stopped, ft.tags, DefaultTag)
		}
	})
}

// TestMagnet has the metadata of magnet links arrive.
func TestMagnet(t *testing.T) {
	files := []enginetest.TorrentFile{{Path: "a.bin", Size: 1000}, {Path: "b.bin", Size: 3000}}
	start := func(t *testing.T, name string, req engine.AddRequest) (*Engine, *fakeQBT, engine.InfoHash, []byte) {
		t.Helper()
		e, f := newFakeEngine(t)
		data, hash := enginetest.MultiFileTorrent(name, files...)
		req.Magnet = enginetest.Magnet(hash, "from the link")
		add(t, e, req)
		return e, f, hash, data
	}
	hasMeta := func(st engine.Status) bool { return st.Size > 0 }

	t.Run("name", func(t *testing.T) {
		e, f, hash, data := start(t, "real name", engine.AddRequest{})
		f.giveMetadata(t, hash, data)
		if st := waitStatus(t, e, hash, "past the metadata", hasMeta); st.Name != "real name" || st.State != engine.StateDownloading {
			t.Errorf("Name, State = %q, %s; want that of the metadata, downloading", st.Name, st.State)
		}
	})
	t.Run("skip", func(t *testing.T) {
		e, f, hash, data := start(t, "skip", engine.AddRequest{SkipFiles: []int{0, 9}})
		f.giveMetadata(t, hash, data)
		waitStatus(t, e, hash, "with b.bin only", func(st engine.Status) bool { return st.Size == 3000 })
		f.change(t, hash, func(ft *fakeTorrent) {
			if ft.stopped {
				t.Error("the torrent is still stopped after its files were skipped")
			}
		})
	})
	t.Run("retry", func(t *testing.T) {
		e, f, hash, data := start(t, "retry", engine.AddRequest{SkipFiles: []int{0}})
		failed := 0
		f.setHook(func(method string, w http.ResponseWriter, _ *http.Request) bool {
			if method != "torrents/filePrio" || failed == 3 {
				return false
			}
			failed++
			http.Error(w, "", http.StatusInternalServerError)
			return true
		})
		f.giveMetadata(t, hash, data)
		waitStatus(t, e, hash, "with b.bin only", func(st engine.Status) bool { return st.Size == 3000 })
	})
	t.Run("selected before the skip", func(t *testing.T) {
		e, f, hash, data := start(t, "selected", engine.AddRequest{SkipFiles: []int{0}})
		// The engine cannot prepare it yet, but the user selects.
		f.failOn("torrents/start", http.StatusInternalServerError)
		f.giveMetadata(t, hash, data)
		if err := e.SetFileSelection(t.Context(), hash, []int{1}); err != nil {
			t.Fatalf("SetFileSelection error = %v", err)
		}
		f.setHook(nil)
		waitStatus(t, e, hash, "prepared", func(engine.Status) bool { return e.state(e.order[0]).pending == nil })
		list, err := e.Files(t.Context(), hash)
		if err != nil || len(list) != 2 || !list[0].Selected || list[1].Selected {
			t.Errorf("Files = %+v, %v; want only a.bin selected", list, err)
		}
	})
	t.Run("completed", func(t *testing.T) {
		e, f, hash, data := start(t, "completed", engine.AddRequest{Completed: true})
		f.giveMetadata(t, hash, data)
		st := waitStatus(t, e, hash, "in error", func(st engine.Status) bool { return st.State == engine.StateError })
		if !strings.HasPrefix(st.Error, engine.ErrFilesMissing.Error()) {
			t.Errorf("Error = %q, want missing files", st.Error)
		}
		f.change(t, hash, func(ft *fakeTorrent) {
			if !ft.stopped {
				t.Error("the torrent with missing files runs")
			}
		})
	})
	t.Run("paused", func(t *testing.T) {
		e, f, hash, data := start(t, "paused", engine.AddRequest{SkipFiles: []int{0}, Paused: true})
		f.giveMetadata(t, hash, data)
		waitStatus(t, e, hash, "prepared", func(engine.Status) bool { return e.state(e.order[0]).pending == nil })
		if st := waitStatus(t, e, hash, "past the metadata", hasMeta); st.State != engine.StatePaused || st.Size != 3000 {
			t.Errorf("State, Size = %s, %d; want paused, 3000", st.State, st.Size)
		}
	})
	// The metadata tells qBittorrent the v2 hash, so the ID changes.
	t.Run("hybrid", func(t *testing.T) {
		e, f, hash, data := start(t, "hybrid", engine.AddRequest{})
		f.giveMetadata(t, hash, data)
		id := enginetest.Hash("the v2 hash")
		f.change(t, hash, func(ft *fakeTorrent) { ft.id = id.String() })
		// Pause is the first to see it.
		if err := e.Pause(t.Context(), hash); err != nil {
			t.Fatalf("Pause error = %v", err)
		}
		f.change(t, hash, func(ft *fakeTorrent) {
			if !ft.stopped {
				t.Error("the torrent is not stopped")
			}
		})
		waitStatus(t, e, hash, "past the metadata", hasMeta)
		if list, err := e.Files(t.Context(), hash); err != nil || len(list) != 2 {
			t.Errorf("Files = %+v, %v; want two", list, err)
		}
		if err := e.Remove(t.Context(), hash, false); err != nil || f.count() != 0 {
			t.Errorf("Remove error = %v, %d torrents left; want none", err, f.count())
		}
	})
}

// TestPausedCompleteIsChecked checks that a complete torrent restored paused
// is checked, so that it is not reported with nothing downloaded.
func TestPausedCompleteIsChecked(t *testing.T) {
	e, _ := newFakeEngine(t)
	dir := t.TempDir()
	data, hash := enginetest.DataTorrent("done", enginetest.TorrentFile{Path: "a.bin", Size: 100})
	if err := os.MkdirAll(filepath.Join(dir, "done"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "done", "a.bin"), enginetest.FileData("a.bin", 100), 0o600); err != nil {
		t.Fatal(err)
	}
	add(t, e, engine.AddRequest{Torrent: data, SavePath: dir, Completed: true, Paused: true})
	st := waitStatus(t, e, hash, "complete", func(st engine.Status) bool { return st.Progress == 1 })
	if st.State != engine.StatePaused {
		t.Errorf("State = %s, want %s", st.State, engine.StatePaused)
	}
}

// TestGone removes a torrent in qBittorrent, behind the engine.
func TestGone(t *testing.T) {
	f, opts := newFake(t)
	opts.settleTime = 100 * time.Millisecond
	e := startFakeEngine(t, opts)
	ctx := t.Context()
	data, hash := enginetest.Torrent("gone.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	f.mu.Lock()
	f.torrents = nil
	f.mu.Unlock()

	waitStatus(t, e, hash, "in error", func(st engine.Status) bool { return st.State == engine.StateError })
	list, err := e.List(ctx)
	if err != nil || len(list) != 1 || list[0].State != engine.StateError || list[0].Error != errGone.Error() || list[0].Name != "gone.bin" {
		t.Errorf("List = %+v, %v; want gone.bin in error", list, err)
	}
	if _, err := e.Files(ctx, hash); !errors.Is(err, errGone) || errors.Is(err, engine.ErrNotFound) {
		t.Errorf("Files error = %v, want errGone", err)
	}
	if err := e.Verify(ctx, hash); !errors.Is(err, errGone) {
		t.Errorf("Verify error = %v, want errGone", err)
	}
	if err := e.Remove(ctx, hash, true); err != nil {
		t.Errorf("Remove error = %v", err)
	}
}

// TestTagRemoved lists a torrent whose tag was removed in the WebUI.
func TestTagRemoved(t *testing.T) {
	e, f := newFakeEngine(t)
	data, hash := enginetest.Torrent("untagged.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	waitStatus(t, e, hash, "reported", func(st engine.Status) bool { return st.Peers > 0 })
	f.change(t, hash, func(ft *fakeTorrent) { ft.tags, ft.savePath = "", "/moved" })
	waitReport(t, e, hash, "without its tag", func(r *qbt.Torrent) bool { return r.Tags == "" && r.SavePath == "/moved" })
	if list, err := e.List(t.Context()); err != nil || len(list) != 1 || list[0].State != engine.StateDownloading {
		t.Errorf("List = %+v, %v; want the torrent downloading", list, err)
	}
}

// TestStatusNumbers checks the figures that come straight from the report.
func TestStatusNumbers(t *testing.T) {
	e, _ := newFakeEngine(t)
	data, hash := enginetest.Torrent("numbers.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	st := waitStatus(t, e, hash, "reported", func(st engine.Status) bool { return st.Peers > 0 })
	if st.Peers != 3 || st.DownloadRate != 10 || st.UploadRate != 20 || st.BytesUploaded != 5000 {
		t.Errorf("Get = %+v; want 3 peers, the rates 10, 20 and 5000 bytes uploaded", st)
	}
}

// TestFailedCommands checks that a command qBittorrent refuses is an error
// and changes nothing in the engine.
func TestFailedCommands(t *testing.T) {
	e, f := newFakeEngine(t)
	ctx := t.Context()
	data, hash := enginetest.Torrent("commands.bin", 1000)
	add(t, e, engine.AddRequest{Torrent: data})
	for method, call := range map[string]func() error{
		"torrents/stop":             func() error { return e.Pause(ctx, hash) },
		"torrents/start":            func() error { return e.Resume(ctx, hash) },
		"torrents/recheck":          func() error { return e.Verify(ctx, hash) },
		"torrents/delete":           func() error { return e.Remove(ctx, hash, false) },
		"torrents/files":            func() error { return e.SetFileSelection(ctx, hash, nil) },
		"torrents/export":           func() error { _, err := e.MetaInfo(ctx, hash); return err },
		"transfer/setDownloadLimit": func() error { return e.SetRateLimits(ctx, engine.RateLimits{Download: 1}) },
		"transfer/setUploadLimit":   func() error { return e.SetRateLimits(ctx, engine.RateLimits{Upload: 1}) },
	} {
		f.failOn(method, http.StatusInternalServerError)
		if err := call(); err == nil {
			t.Errorf("%s fails: the engine returns no error", method)
		}
		f.setHook(nil)
	}
	if st, err := e.Get(ctx, hash); err != nil || st.State != engine.StateDownloading {
		t.Errorf("Get = %+v, %v; want it still downloading", st, err)
	}
}

func TestMissingFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "dir"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "short"), make([]byte, 5), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		file qbt.File
		skip bool
		want string // empty for no error
	}{
		"there":            {qbt.File{Name: "short", Size: 5}, false, ""},
		"short":            {qbt.File{Name: "short", Size: 6}, false, "short has 5 of its 6 bytes"},
		"gone":             {qbt.File{Name: "gone", Size: 1}, false, "gone"},
		"gone and skipped": {qbt.File{Name: "gone", Size: 1}, true, ""},
		"gone and empty":   {qbt.File{Name: "gone", Size: 0}, false, ""},
		"a directory":      {qbt.File{Name: "dir", Size: 1}, false, "not a regular file"},
		"outside":          {qbt.File{Name: "../x", Size: 1}, false, "x"},
	} {
		err := missingFiles(dir, []qbt.File{tt.file}, []bool{tt.skip})
		if tt.want == "" {
			if err != nil {
				t.Errorf("%s: error = %v, want none", name, err)
			}
			continue
		}
		if !errors.Is(err, engine.ErrFilesMissing) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want ErrFilesMissing with %q", name, err, tt.want)
		}
	}
	if err := missingFiles(filepath.Join(dir, "none"), nil, nil); !errors.Is(err, engine.ErrFilesMissing) {
		t.Errorf("no save path: error = %v, want ErrFilesMissing", err)
	}
}
