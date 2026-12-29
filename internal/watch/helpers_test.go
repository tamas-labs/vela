package watch

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/fake"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// stableDelay is the wait of a pending file in the tests.
const stableDelay = 20 * time.Millisecond

// waitTimeout bounds every wait of the tests.
const waitTimeout = 10 * time.Second

// logBuffer collects the log lines of a test; safe for concurrent use.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// count returns how many lines contain s.
func (b *logBuffer) count(s string) int {
	n := 0
	for line := range strings.SplitSeq(b.String(), "\n") {
		if strings.Contains(line, s) {
			n++
		}
	}
	return n
}

// fakeNotifier is a notifier the test drives: it records the watches and
// sends the events the test gives it. With limit set, a watch past it is
// ENOSPC.
type fakeNotifier struct {
	mu     sync.Mutex
	wds    map[string]int // absolute path to watch descriptor
	paths  map[int]string
	next   int
	limit  int
	ch     chan notifyEvent
	closed bool
	failed error // set by fail
}

func newFakeNotifier(limit int) *fakeNotifier {
	return &fakeNotifier{wds: map[string]int{}, paths: map[int]string{}, limit: limit, ch: make(chan notifyEvent, 64)}
}

func (n *fakeNotifier) add(path string) (int, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if wd, ok := n.wds[path]; ok {
		return wd, nil
	}
	if n.limit > 0 && len(n.wds) >= n.limit {
		return 0, fmt.Errorf("watch %s: %w", path, syscall.ENOSPC)
	}
	n.next++
	n.wds[path], n.paths[n.next] = n.next, path
	return n.next, nil
}

func (n *fakeNotifier) remove(wd int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.wds, n.paths[wd])
	delete(n.paths, wd)
}

func (n *fakeNotifier) events() <-chan notifyEvent { return n.ch }
func (n *fakeNotifier) err() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.failed
}

// fail ends the events as a failed reading does.
func (n *fakeNotifier) fail(err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.failed, n.closed = err, true
	close(n.ch)
}

func (n *fakeNotifier) close() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.closed {
		n.closed = true
		close(n.ch)
	}
	return nil
}

// watched reports whether the directory at the absolute path is watched.
func (n *fakeNotifier) watched(path string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.wds[path]
	return ok
}

// count returns the number of watches.
func (n *fakeNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.wds)
}

// isClosed reports whether close was called.
func (n *fakeNotifier) isClosed() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.closed
}

// send sends an event of the watched directory dir, an absolute path.
func (n *fakeNotifier) send(t *testing.T, dir string, kind eventKind, name string) {
	t.Helper()
	n.mu.Lock()
	wd, ok := n.wds[dir]
	n.mu.Unlock()
	if !ok && kind != overflow {
		t.Fatalf("send: %s is not watched", dir)
	}
	n.ch <- notifyEvent{wd: wd, kind: kind, name: name}
}

// env is a watch folder on a real service with the fake engine and a real
// store, in a temporary download root.
type env struct {
	t    *testing.T
	root string
	db   *sqlite.DB
	eng  *fake.Engine
	svc  *service.Service
	w    *Watcher
	logs *logBuffer

	mu        sync.Mutex
	notifiers []*fakeNotifier
}

// setup configures an env: the settings of the watch folder and the
// options of the watcher.
type setup struct {
	watch service.WatchFolder
	// limit is the watch limit of the fake notifiers; 0 is none.
	limit int
	// inotify uses the real notifier in place of the fake.
	inotify bool
	// opts changes the options of the watcher.
	opts func(*Options)
	// before runs before the watcher starts.
	before func(e *env)
}

// newEnv starts a service and a watch folder on it; both stop when the
// test ends.
func newEnv(t *testing.T, s setup) *env {
	t.Helper()
	e := &env{t: t, root: filepath.Join(t.TempDir(), "downloads"), logs: &logBuffer{}}
	if err := os.MkdirAll(e.root, 0o750); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), sqlite.FileName), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.db = db
	eng := fake.New()
	e.eng = eng
	svc, err := service.New(t.Context(), eng, db, service.Options{
		DownloadDir: e.root, MaxActiveDownloads: 3, WatchFolder: s.watch, PollInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	t.Cleanup(func() {
		ctx := context.Background()
		if e.w != nil {
			if err := e.w.Close(ctx); err != nil {
				t.Errorf("watcher Close() error = %v", err)
			}
		}
		if err := svc.Close(ctx); err != nil {
			t.Errorf("service Close() error = %v", err)
		}
		if err := eng.Close(); err != nil {
			t.Errorf("engine Close() error = %v", err)
		}
		if err := db.Close(); err != nil {
			t.Errorf("store Close() error = %v", err)
		}
	})
	if s.before != nil {
		s.before(e)
	}
	e.start(s)
	return e
}

// start starts a watcher, after a Close of the one before.
func (e *env) start(s setup) {
	e.t.Helper()
	opts := Options{
		DownloadDir: e.root,
		Service:     e.svc,
		Store:       e.db,
		Logger:      slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		stableDelay: stableDelay,
		watchLimit:  func() string { return "8192" },
	}
	if !s.inotify {
		opts.newNotifier = func() (notifier, error) {
			n := newFakeNotifier(s.limit)
			e.mu.Lock()
			e.notifiers = append(e.notifiers, n)
			e.mu.Unlock()
			return n, nil
		}
	}
	if s.opts != nil {
		s.opts(&opts)
	}
	w, err := New(opts)
	if err != nil {
		e.t.Fatalf("New() error = %v", err)
	}
	e.w = w
}

// restart closes the watcher and starts another one on the same service
// and store.
func (e *env) restart(s setup) {
	e.t.Helper()
	if err := e.w.Close(e.t.Context()); err != nil {
		e.t.Fatalf("Close() error = %v", err)
	}
	e.w = nil
	e.start(s)
}

// notifier returns the last fake notifier, once the watcher made one.
func (e *env) notifier() *fakeNotifier {
	e.t.Helper()
	var n *fakeNotifier
	waitFor(e.t, "a notifier", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		if len(e.notifiers) == 0 {
			return false
		}
		n = e.notifiers[len(e.notifiers)-1]
		return true
	})
	return n
}

// abs returns the absolute path of rel under the root.
func (e *env) abs(rel string) string {
	return filepath.Join(e.root, filepath.FromSlash(rel))
}

// write writes data to rel under the root, creating its directories.
func (e *env) write(rel string, data []byte) {
	e.t.Helper()
	p := e.abs(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// scans waits until the log has n scans of the watch folder, and the last one
// is over: its line comes before its end, and until then a Rescan starts none.
func (e *env) scans(n int) {
	e.t.Helper()
	waitFor(e.t, fmt.Sprintf("%d scans", n), func() bool {
		return e.logs.count("watch folder scanned") >= n && !e.w.scanning.Load()
	})
}

// events waits until the watch folder has processed n files, and returns
// their events, the oldest first.
func (e *env) events(n int) []Event {
	e.t.Helper()
	var evs []Event
	waitFor(e.t, fmt.Sprintf("%d events", n), func() bool {
		var err error
		evs, err = e.w.Events(e.t.Context())
		if err != nil {
			e.t.Fatal(err)
		}
		return len(evs) >= n
	})
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
	return evs
}

// quiet waits long enough for a file to be processed, and fails if the
// watch folder processed more than n files by then.
func (e *env) quiet(n int) {
	e.t.Helper()
	time.Sleep(10 * stableDelay)
	evs, err := e.w.Events(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	if len(evs) > n {
		e.t.Fatalf("events = %+v, want %d", evs, n)
	}
}

// dirs returns the save directory of each torrent of the service, by info
// hash.
func (e *env) dirs() map[engine.InfoHash]string {
	e.t.Helper()
	ts, err := e.svc.List(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	dirs := make(map[engine.InfoHash]string, len(ts))
	for _, t := range ts {
		dirs[t.InfoHash] = t.Dir
	}
	return dirs
}

// row returns the store's row of rel.
func (e *env) row(rel string) (store.WatchFile, error) {
	return e.db.GetWatchFile(e.t.Context(), rel)
}

// enable turns the watch folder on or off through the service.
func (e *env) enable(on bool) {
	e.t.Helper()
	if _, err := e.svc.UpdateSettings(e.t.Context(), service.SettingsPatch{
		WatchFolder: &service.WatchFolderPatch{Enabled: &on},
	}); err != nil {
		e.t.Fatal(err)
	}
}

// waitFor polls cond until it holds, and fails the test after waitTimeout.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// on is the setting of a watch folder that is on, keeping the files.
func on() service.WatchFolder {
	return service.WatchFolder{Enabled: true, ProcessedAction: service.ProcessedKeep}
}

// wantResults fails unless the events have the results, in order.
func wantResults(t *testing.T, evs []Event, want ...Result) {
	t.Helper()
	got := make([]Result, len(evs))
	for i, ev := range evs {
		got[i] = ev.Result
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("results = %v, want %v (events %+v)", got, want, evs)
	}
}
