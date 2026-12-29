package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// TestAddsNextToFile checks that a torrent is saved in the folder of its
// file: in the root, in a folder and deeper, found by the first scan or by
// a change.
func TestAddsNextToFile(t *testing.T) {
	x, xh := enginetest.Torrent("x.mkv", 1000)
	y, yh := enginetest.Torrent("y.mkv", 1000)
	z, zh := enginetest.Torrent("z.mkv", 1000)
	e := newEnv(t, setup{watch: on(), before: func(e *env) {
		e.write("Filmek/x.torrent", x)
		e.write("Filmek/Sub/Deep/y.torrent", y)
		e.write("z.TORRENT", z)
		e.write("Filmek/notes.txt", []byte("not a torrent"))
		// The hidden folders and those of DSM are left out.
		for i, dir := range []string{"@eaDir", "Filmek/.hidden", "#recycle"} {
			data, _ := enginetest.Torrent(fmt.Sprintf("hidden%d.mkv", i), 1000)
			e.write(dir+"/h.torrent", data)
		}
	}})
	wantResults(t, e.events(3), ResultAdded, ResultAdded, ResultAdded)
	want := map[engine.InfoHash]string{xh: "Filmek", yh: "Filmek/Sub/Deep", zh: ""}
	if got := e.dirs(); !maps.Equal(got, want) {
		t.Errorf("dirs = %v, want %v", got, want)
	}
	row, err := e.row("Filmek/Sub/Deep/y.torrent")
	if err != nil || row.InfoHash != yh || row.Result != string(ResultAdded) || row.Size != int64(len(y)) {
		t.Errorf("row = %+v, %v; want the processed file with %s", row, err, yh)
	}

	// A new folder, deeper, and a file written in a watched folder.
	n := e.notifier()
	v, vh := enginetest.Torrent("v.mkv", 1000)
	w, wh := enginetest.Torrent("w.mkv", 1000)
	e.write("Filmek/New/Deeper/w.torrent", w)
	n.send(t, e.abs("Filmek"), dirCreated, "New")
	e.write("Filmek/Sub/v.torrent", v)
	n.send(t, e.abs("Filmek/Sub"), fileWritten, "v.torrent")
	wantResults(t, e.events(5), ResultAdded, ResultAdded, ResultAdded, ResultAdded, ResultAdded)
	want[vh], want[wh] = "Filmek/Sub", "Filmek/New/Deeper"
	if got := e.dirs(); !maps.Equal(got, want) {
		t.Errorf("dirs = %v, want %v", got, want)
	}
	if !n.watched(e.abs("Filmek/New/Deeper")) {
		t.Error("the new folder is not watched")
	}
	if c := e.logs.count("watch folder added a torrent"); c != 5 {
		t.Errorf("log has %d added lines, want 5", c)
	}
}

// TestSameTorrentOtherName checks that a torrent is added once, by its info
// hash, whatever the name of its file.
func TestSameTorrentOtherName(t *testing.T) {
	x, xh := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on(), before: func(e *env) {
		e.write("Filmek/x.torrent", x)
		e.write("Filmek/x (1).torrent", x)
	}})
	evs := e.events(2)
	wantResults(t, evs, ResultAdded, ResultAlreadyExists)
	for _, ev := range evs {
		if ev.InfoHash != xh {
			t.Errorf("event %+v, want the hash %s", ev, xh)
		}
	}
	if got := e.dirs(); len(got) != 1 {
		t.Errorf("torrents = %v, want one", got)
	}
	if e.logs.count("already in the list") != 1 {
		t.Errorf("log = %s, want one line of a torrent already in the list", e.logs)
	}
	// A torrent added through the API is in the list for the watch folder
	// too.
	y, _ := enginetest.Torrent("y.mkv", 1000)
	if _, err := e.svc.Add(t.Context(), service.Source{Torrent: y}, "Other", true); err != nil {
		t.Fatal(err)
	}
	e.write("y.torrent", y)
	e.notifier().send(t, e.root, fileWritten, "y.torrent")
	wantResults(t, e.events(3), ResultAdded, ResultAlreadyExists, ResultAlreadyExists)
}

// TestContentNotAdded checks that a .torrent file in the content of a
// known torrent starts no download: the scans leave the content out, and a
// file written there is skipped.
func TestContentNotAdded(t *testing.T) {
	pack, _ := enginetest.MultiFileTorrent("Pack", enginetest.TorrentFile{Path: "a.mkv", Size: 100})
	inner, _ := enginetest.Torrent("inner.mkv", 100)
	e := newEnv(t, setup{watch: on(), before: func(e *env) {
		if _, err := e.svc.Add(t.Context(), service.Source{Torrent: pack}, "Filmek", false); err != nil {
			t.Fatal(err)
		}
		e.write("Filmek/Pack/inner.torrent", inner)
		e.write("Filmek/Pack/Sub/deeper.torrent", inner)
		if err := os.MkdirAll(e.abs("Filmek/Later"), 0o750); err != nil {
			t.Fatal(err)
		}
	}})
	e.scans(1)
	n := e.notifier()
	if n.watched(e.abs("Filmek/Pack")) || n.watched(e.abs("Filmek/Pack/Sub")) {
		t.Error("the content of a torrent is watched")
	}
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.scans(2)
	e.quiet(0)

	// A folder watched before a torrent of that name was added.
	later, _ := enginetest.MultiFileTorrent("Later", enginetest.TorrentFile{Path: "b.mkv", Size: 100})
	if _, err := e.svc.Add(t.Context(), service.Source{Torrent: later}, "Filmek", false); err != nil {
		t.Fatal(err)
	}
	e.write("Filmek/Later/in.torrent", inner)
	n.send(t, e.abs("Filmek/Later"), fileWritten, "in.torrent")
	evs := e.events(1)
	wantResults(t, evs, ResultSkipped)
	if got := e.dirs(); len(got) != 2 {
		t.Errorf("torrents = %v, want the two added by hand", got)
	}
	// Skipped once: the file is not processed again.
	if row, err := e.row("Filmek/Later/in.torrent"); err != nil || row.Result != string(ResultSkipped) {
		t.Errorf("row = %+v, %v; want skipped", row, err)
	}
}

// TestRemovedNotAddedAgain checks that the file of a torrent removed from
// Vela is not added again after a restart: it was processed already.
func TestRemovedNotAddedAgain(t *testing.T) {
	x, xh := enginetest.Torrent("x.mkv", 1000)
	s := setup{watch: on(), before: func(e *env) { e.write("Filmek/x.torrent", x) }}
	e := newEnv(t, s)
	wantResults(t, e.events(1), ResultAdded)
	if err := e.svc.Remove(t.Context(), xh, false); err != nil {
		t.Fatal(err)
	}
	e.restart(setup{watch: on()})
	e.scans(2)
	e.quiet(0)
	if got := e.dirs(); len(got) != 0 {
		t.Errorf("torrents = %v, want none", got)
	}

	// A changed file is processed again.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(e.abs("Filmek/x.torrent"), later, later); err != nil {
		t.Fatal(err)
	}
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantResults(t, e.events(1), ResultAdded)
}

// TestHalfCopied checks that a file whose size keeps changing is not
// processed, and is once it stops. In a synctest bubble the time stands still
// while the test or the watcher works, so a slow machine cannot make a pause
// between two writes as long as the wait of the watcher.
func TestHalfCopied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x, xh := enginetest.Torrent("x.mkv", 1000)
		e := newEnv(t, setup{watch: on()})
		e.scans(1)
		n := e.notifier()
		e.write("x.torrent", x[:len(x)/2])
		n.send(t, e.root, fileWritten, "x.torrent")
		f, err := os.OpenFile(e.abs("x.torrent"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range x[len(x)/2 : len(x)/2+15] {
			time.Sleep(stableDelay / 2)
			if _, err := f.Write([]byte{b}); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if evs, _ := e.w.Events(t.Context()); len(evs) != 0 {
			t.Fatalf("events while the file was copied = %+v, want none", evs)
		}
		e.write("x.torrent", x)
		n.send(t, e.root, fileWritten, "x.torrent")
		evs := e.events(1)
		wantResults(t, evs, ResultAdded)
		if evs[0].InfoHash != xh {
			t.Errorf("event %+v, want the hash %s", evs[0], xh)
		}
	})
}

// TestRescanFindsMissed checks that a rescan finds a file the watching
// missed.
func TestRescanFindsMissed(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on()})
	e.scans(1)
	e.write("Filmek/x.torrent", x) // no event
	e.quiet(0)
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatalf("Rescan() error = %v", err)
	}
	wantResults(t, e.events(1), ResultAdded)
	if got := e.logs.count("reason=requested"); got != 1 {
		t.Errorf("log has %d requested scans, want 1", got)
	}
}

func TestRescanDisabled(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: service.WatchFolder{ProcessedAction: service.ProcessedKeep}, before: func(e *env) {
		e.write("x.torrent", x)
	}})
	if err := e.w.Rescan(t.Context()); !errors.Is(err, ErrDisabled) {
		t.Errorf("Rescan() error = %v, want ErrDisabled", err)
	}
	e.quiet(0)
}

// TestRescanWhileScanning checks that a rescan asked for while one runs
// starts none.
func TestRescanWhileScanning(t *testing.T) {
	e := newEnv(t, setup{watch: on()})
	e.scans(1)
	e.w.scanning.Store(true)
	err := e.w.Rescan(t.Context())
	e.w.scanning.Store(false)
	if err != nil {
		t.Fatalf("Rescan() error = %v", err)
	}
	if len(e.w.rescan) != 0 {
		t.Error("a rescan was asked for while one ran")
	}
	// Two asked for at once start one scan.
	for range 2 {
		if err := e.w.Rescan(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	e.scans(2)
	time.Sleep(10 * stableDelay)
	if got := e.logs.count("watch folder scanned"); got > 3 {
		t.Errorf("%d scans, want at most 3", got)
	}
}

// TestEnableDisable checks that turning the watch folder on scans the
// root, and turning it off closes the watches.
func TestEnableDisable(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	y, _ := enginetest.Torrent("y.mkv", 1000)
	e := newEnv(t, setup{watch: service.WatchFolder{ProcessedAction: service.ProcessedKeep}, before: func(e *env) {
		e.write("x.torrent", x)
	}})
	e.quiet(0)
	e.enable(true)
	wantResults(t, e.events(1), ResultAdded)
	n := e.notifier()
	if !n.watched(e.root) {
		t.Error("the root is not watched")
	}

	e.enable(false)
	waitFor(t, "the watches closed", n.isClosed)
	e.write("y.torrent", y)
	if err := e.w.Rescan(t.Context()); !errors.Is(err, ErrDisabled) {
		t.Errorf("Rescan() while off error = %v, want ErrDisabled", err)
	}
	e.quiet(1)
	if got := e.logs.count("watch folder off"); got != 1 {
		t.Errorf("log has %d off lines, want 1", got)
	}

	// On again: a new scan, with new watches.
	e.enable(true)
	wantResults(t, e.events(2), ResultAdded, ResultAdded)
	if e.notifier() == n {
		t.Error("the watches were not set again")
	}
}

// TestWatchLimit checks that a full watch table is warned of once, with
// the limit and what to do, and that the scans still find the files.
func TestWatchLimit(t *testing.T) {
	var files [4][]byte
	for i := range files {
		files[i], _ = enginetest.Torrent(fmt.Sprintf("%d.mkv", i), 1000)
	}
	e := newEnv(t, setup{watch: on(), limit: 2, before: func(e *env) {
		e.write("r.torrent", files[0])
		e.write("a/a.torrent", files[1])
		e.write("b/b.torrent", files[2])
		e.write("c/c.torrent", files[3])
	}})
	wantResults(t, e.events(4), ResultAdded, ResultAdded, ResultAdded, ResultAdded)
	if got := e.notifier().count(); got != 2 {
		t.Errorf("watches = %d, want 2", got)
	}
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.scans(2)
	lines := e.logs.count("inotify watch limit reached")
	if lines != 1 {
		t.Fatalf("log has %d warnings of the limit, want 1:\n%s", lines, e.logs)
	}
	for _, want := range []string{"max_user_watches=8192", "watches=2", "fs.inotify.max_user_watches"} {
		if e.logs.count(want) == 0 {
			t.Errorf("log has no %q:\n%s", want, e.logs)
		}
	}
}

// TestOverflow checks that lost changes start a full scan.
func TestOverflow(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on()})
	e.scans(1)
	e.write("deep/er/x.torrent", x)
	e.notifier().send(t, "", overflow, "")
	wantResults(t, e.events(1), ResultAdded)
	if e.logs.count("reason=overflow") != 1 {
		t.Errorf("log = %s, want a scan for the overflow", e.logs)
	}
}

// TestNotifierFails checks that the watch folder goes on with its scans
// when the reading of the changes fails.
func TestNotifierFails(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on()})
	e.scans(1)
	e.notifier().fail(errors.New("read inotify events: bad"))
	waitFor(t, "the failure logged", func() bool { return e.logs.count("stopped watching") == 1 })
	if e.logs.count("bad") == 0 {
		t.Errorf("log = %s, want the error", e.logs)
	}
	e.write("x.torrent", x)
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantResults(t, e.events(1), ResultAdded)
}

// TestNoInotify checks that without inotify the watch folder works by its
// scans alone.
func TestNoInotify(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on(), opts: func(o *Options) {
		o.newNotifier = func() (notifier, error) { return nil, errUnsupported }
	}, before: func(e *env) { e.write("x.torrent", x) }})
	wantResults(t, e.events(1), ResultAdded)
	if e.logs.count("only by its rescans") != 1 {
		t.Errorf("log = %s, want a line of the scans alone", e.logs)
	}
}

// TestMovedAway checks that a folder moved out is no longer watched, nor
// the folders under it, and that a gone watch is forgotten.
func TestMovedAway(t *testing.T) {
	e := newEnv(t, setup{watch: on(), before: func(e *env) {
		for _, d := range []string{"a/b/c", "ab", "x"} {
			if err := os.MkdirAll(e.abs(d), 0o750); err != nil {
				t.Fatal(err)
			}
		}
	}})
	e.scans(1)
	n := e.notifier()
	n.send(t, e.root, dirMovedAway, "a")
	for _, d := range []string{"a", "a/b", "a/b/c"} { // removed in any order
		waitFor(t, "the watch of "+d+" removed", func() bool { return !n.watched(e.abs(d)) })
	}
	if !n.watched(e.abs("ab")) {
		t.Error("ab, a sibling, is not watched")
	}
	// The watch of x is gone; a later event of it is ignored.
	n.mu.Lock()
	wd := n.wds[e.abs("x")]
	n.mu.Unlock()
	n.ch <- notifyEvent{wd: wd, kind: watchGone}
	n.ch <- notifyEvent{wd: wd, kind: fileWritten, name: "y.torrent"}
	e.quiet(0)
}

// TestRename checks ProcessedRename: .added for an added torrent and one
// in the list, .failed for an invalid file; a taken name is not replaced.
func TestRename(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	y, _ := enginetest.Torrent("y.mkv", 1000)
	watch := service.WatchFolder{Enabled: true, ProcessedAction: service.ProcessedRename}
	e := newEnv(t, setup{watch: watch, before: func(e *env) {
		e.write("a/x.torrent", x)
		e.write("b/x (1).torrent", x)
		e.write("c/bad.torrent", []byte("not bencode"))
		e.write("d/y.torrent", y)
		e.write("d/y.torrent.added", []byte("taken"))
	}})
	e.events(4)
	for _, p := range []string{"a/x.torrent.added", "b/x (1).torrent.added", "c/bad.torrent.failed", "d/y.torrent"} {
		if _, err := os.Lstat(e.abs(p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	for _, p := range []string{"a/x.torrent", "b/x (1).torrent", "c/bad.torrent"} {
		if _, err := os.Lstat(e.abs(p)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s still there: %v", p, err)
		}
	}
	if data, _ := os.ReadFile(e.abs("d/y.torrent.added")); string(data) != "taken" {
		t.Errorf("the taken name was replaced: %q", data)
	}
	if e.logs.count("the new name is taken") != 1 {
		t.Errorf("log = %s, want a warning of the taken name", e.logs)
	}
	// The renamed files are not processed again.
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.scans(2)
	e.quiet(4)
}

// TestInvalid checks the files that are not added: not a .torrent file,
// or too large.
func TestInvalid(t *testing.T) {
	e := newEnv(t, setup{watch: on(), before: func(e *env) {
		e.write("bad.torrent", []byte("d4:infoi1ee"))
		f, err := os.Create(e.abs("large.torrent"))
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(f.Truncate(maxTorrentSize+1), f.Close()); err != nil {
			t.Fatal(err)
		}
	}})
	evs := e.events(2)
	wantResults(t, evs, ResultInvalid, ResultInvalid)
	byPath := map[string]Event{}
	for _, ev := range evs {
		byPath[ev.Path] = ev
	}
	if ev := byPath["bad.torrent"]; !strings.Contains(ev.Error, ".torrent file") || !ev.InfoHash.IsZero() {
		t.Errorf("event of bad.torrent = %+v", ev)
	}
	if ev := byPath["large.torrent"]; ev.Error != "the file is larger than 10 MiB" {
		t.Errorf("event of large.torrent = %+v", ev)
	}
	if e.logs.count("watch folder found an invalid file") != 2 {
		t.Errorf("log = %s, want two invalid files", e.logs)
	}
	if row, err := e.row("bad.torrent"); err != nil || row.Result != string(ResultInvalid) || !row.InfoHash.IsZero() {
		t.Errorf("row = %+v, %v", row, err)
	}
}

// TestPendingLimit checks that the files past the limit of the waiting
// ones are processed by a scan once those are done.
func TestPendingLimit(t *testing.T) {
	e := newEnv(t, setup{watch: on(), opts: func(o *Options) { o.maxPending = 2 }, before: func(e *env) {
		for i := range 5 {
			data, _ := enginetest.Torrent(fmt.Sprintf("%d.mkv", i), 1000)
			e.write(fmt.Sprintf("%d.torrent", i), data)
		}
	}})
	e.events(5)
	if got := len(e.dirs()); got != 5 {
		t.Errorf("torrents = %d, want 5", got)
	}
	if e.logs.count("too many files waiting") == 0 {
		t.Errorf("log = %s, want a warning of the files left out", e.logs)
	}
}

// alwaysFailing fails every Get, as a service that cannot answer.
type alwaysFailing struct{ Service }

func (alwaysFailing) Get(context.Context, engine.InfoHash) (service.Torrent, error) {
	return service.Torrent{}, errors.New("disk on fire")
}

// TestPendingLimitNoProgress checks that files left out are not scanned for
// again and again while every file fails: the next scan tries them.
func TestPendingLimitNoProgress(t *testing.T) {
	e := newEnv(t, setup{watch: on(), opts: func(o *Options) {
		o.maxPending = 2
		o.Service = alwaysFailing{o.Service}
	}, before: func(e *env) {
		for i := range 5 {
			data, _ := enginetest.Torrent(fmt.Sprintf("%d.torrent", i), 1000)
			e.write(fmt.Sprintf("%d.torrent", i), data)
		}
	}})
	waitFor(t, "the failures logged", func() bool { return e.logs.count("a later scan tries again") >= 2 })
	time.Sleep(10 * stableDelay)
	if got := e.logs.count("watch folder scanned"); got != 1 {
		t.Errorf("%d scans, want only the first while every file fails", got)
	}
}

// TestCleanup checks that a scan forgets the files that are gone.
func TestCleanup(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on(), before: func(e *env) { e.write("a/x.torrent", x) }})
	e.events(1)
	if _, err := e.row("a/x.torrent"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.abs("a/x.torrent")); err != nil {
		t.Fatal(err)
	}
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.scans(2)
	if _, err := e.row("a/x.torrent"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("row of a gone file: error = %v, want ErrNotFound", err)
	}
	if e.logs.count("rows_removed=1") != 1 {
		t.Errorf("log = %s, want one row removed", e.logs)
	}
}

// TestRescanInterval checks that the interval rescans, and that a change
// of it applies. It runs in a synctest bubble, as the interval is only a
// little longer than the wait of a file, which every scan starts again.
func TestRescanInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x, _ := enginetest.Torrent("x.mkv", 1000)
		hour := 50 * time.Millisecond
		e := newEnv(t, setup{watch: on(), opts: func(o *Options) { o.hour = hour }})
		e.scans(1)
		time.Sleep(3 * hour)
		if got := e.logs.count("reason=interval"); got != 0 {
			t.Fatalf("%d scans by the interval, want none while it is 0", got)
		}
		hours := 1
		if _, err := e.svc.UpdateSettings(t.Context(), service.SettingsPatch{
			WatchFolder: &service.WatchFolderPatch{RescanIntervalHours: &hours},
		}); err != nil {
			t.Fatal(err)
		}
		e.write("x.torrent", x) // no event
		wantResults(t, e.events(1), ResultAdded)
		if e.logs.count("reason=interval") == 0 {
			t.Errorf("log = %s, want a scan by the interval", e.logs)
		}
	})
}

// failingService fails Get once, then passes every call to the service.
type failingService struct {
	Service
	failed bool
}

func (f *failingService) Get(ctx context.Context, h engine.InfoHash) (service.Torrent, error) {
	if !f.failed {
		f.failed = true
		return service.Torrent{}, errors.New("disk on fire")
	}
	return f.Service.Get(ctx, h)
}

// TestRetryLater checks that a file whose processing fails for a passing
// reason is not recorded, and a later scan processes it.
func TestRetryLater(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on(), opts: func(o *Options) {
		o.Service = &failingService{Service: o.Service}
	}, before: func(e *env) { e.write("x.torrent", x) }})
	waitFor(t, "the failure logged", func() bool { return e.logs.count("a later scan tries again") == 1 })
	if _, err := e.row("x.torrent"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("row after a failure: error = %v, want ErrNotFound", err)
	}
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantResults(t, e.events(1), ResultAdded)
}

// TestOutage checks that a file that arrives while the torrent client cannot
// be reached is added once it can be again, without a scan, and that the
// tries in between are warned of once.
func TestOutage(t *testing.T) {
	x, hash := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on(), opts: func(o *Options) { o.retryDelay = stableDelay }})
	e.scans(1)
	e.eng.SetAvailable(false)
	e.write("x.torrent", x)
	e.notifier().send(t, e.root, fileWritten, "x.torrent")
	waitFor(t, "two tries", func() bool { return e.logs.count("the torrent client is still not available") >= 1 })
	e.quiet(0)
	if _, err := e.row("x.torrent"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("row during the outage: error = %v, want ErrNotFound", err)
	}

	e.eng.SetAvailable(true)
	wantResults(t, e.events(1), ResultAdded)
	if _, ok := e.dirs()[hash]; !ok {
		t.Error("the torrent is not added after the outage")
	}
	if got := e.logs.count("level=WARN"); got != 1 {
		t.Errorf("%d warnings, want one for the outage:\n%s", got, e.logs)
	}
	if got := e.logs.count("watch folder scanned"); got != 1 {
		t.Errorf("%d scans, want only the first", got)
	}
}

// TestOutagePendingLimit checks that the files past the limit of the waiting
// ones are added after an outage too.
func TestOutagePendingLimit(t *testing.T) {
	e := newEnv(t, setup{watch: on(), opts: func(o *Options) {
		o.maxPending, o.retryDelay = 2, stableDelay
	}, before: func(e *env) {
		e.eng.SetAvailable(false)
		for i := range 5 {
			data, _ := enginetest.Torrent(fmt.Sprintf("%d.mkv", i), 1000)
			e.write(fmt.Sprintf("%d.torrent", i), data)
		}
	}})
	waitFor(t, "two tries", func() bool { return e.logs.count("the torrent client is still not available") >= 1 })
	e.eng.SetAvailable(true)
	e.events(5)
	if got := len(e.dirs()); got != 5 {
		t.Errorf("torrents = %d, want 5", got)
	}
}

func TestEventsRing(t *testing.T) {
	w := &Watcher{}
	if evs, _ := w.Events(t.Context()); len(evs) != 0 {
		t.Fatalf("Events() = %v, want none", evs)
	}
	for i := range 3 {
		w.record(Event{Path: fmt.Sprint(i)})
	}
	if evs, _ := w.Events(t.Context()); paths(evs) != "2 1 0" {
		t.Errorf("Events() = %s, want 2 1 0", paths(evs))
	}
	for i := 3; i < 105; i++ {
		w.record(Event{Path: fmt.Sprint(i)})
	}
	evs, _ := w.Events(t.Context())
	if len(evs) != maxEvents || evs[0].Path != "104" || evs[maxEvents-1].Path != "5" {
		t.Errorf("Events() = %s, want 104 down to 5", paths(evs))
	}
}

// paths returns the paths of the events, separated by spaces.
func paths(evs []Event) string {
	ps := make([]string, len(evs))
	for i, ev := range evs {
		ps[i] = ev.Path
	}
	return strings.Join(ps, " ")
}

func TestIsTorrentName(t *testing.T) {
	for name, want := range map[string]bool{
		"x.torrent": true, "X.TORRENT": true, "a b.Torrent": true,
		".torrent": false, "x.torrent.added": false, "x.torrents": false, "torrent": false,
	} {
		if got := isTorrentName(name); got != want {
			t.Errorf("isTorrentName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestHiddenFolder(t *testing.T) {
	var hidden []string
	for _, name := range []string{"@eaDir", "#recycle", ".git", "Filmek", "#snap", "a@b"} {
		if hiddenFolder(name) {
			hidden = append(hidden, name)
		}
	}
	if want := []string{"@eaDir", "#recycle", ".git"}; !slices.Equal(hidden, want) {
		t.Errorf("hidden = %q, want %q", hidden, want)
	}
}

// failingStore fails every call.
type failingStore struct{}

var errStore = errors.New("database is locked")

func (failingStore) GetWatchFile(context.Context, string) (store.WatchFile, error) {
	return store.WatchFile{}, errStore
}
func (failingStore) PutWatchFile(context.Context, store.WatchFile) error { return errStore }
func (failingStore) WatchFilePaths(context.Context, string, int) ([]string, error) {
	return nil, errStore
}
func (failingStore) DeleteWatchFile(context.Context, string) error { return errStore }

// TestStoreFails checks that a failing store does not stop the watch
// folder: the files are processed, and a torrent is still added once.
func TestStoreFails(t *testing.T) {
	x, _ := enginetest.Torrent("x.mkv", 1000)
	e := newEnv(t, setup{watch: on(), opts: func(o *Options) { o.Store = failingStore{} }, before: func(e *env) {
		e.write("x.torrent", x)
	}})
	wantResults(t, e.events(1), ResultAdded)
	if err := e.w.Rescan(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantResults(t, e.events(2), ResultAdded, ResultAlreadyExists)
	for _, want := range []string{"cannot read a processed file", "cannot record a processed file", "cannot list the processed files"} {
		if e.logs.count(want) == 0 {
			t.Errorf("log has no %q:\n%s", want, e.logs)
		}
	}
	if got := len(e.dirs()); got != 1 {
		t.Errorf("torrents = %d, want 1", got)
	}
}
