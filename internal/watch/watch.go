// Package watch is the watch folder: it adds the .torrent files copied
// anywhere under the download root, each torrent saved in the folder of its
// file. It watches the root with inotify, recursively, and looks through it
// all at the start, on request and every few hours, for what the watching
// missed. A file is processed once, by its size and modification time, and
// a torrent is added once, by its info hash.
package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// ErrDisabled means the watch folder is off (watchFolder.enabled), so it
// does not rescan. Test for it with errors.Is.
var ErrDisabled = errors.New("the watch folder is off")

// Defaults of Options.
const (
	// defaultStableDelay is how long a file must keep its size, checked
	// twice, before it is processed: a file still being copied is not.
	defaultStableDelay = 5 * time.Second
	// defaultMaxPending is how many files may wait for processing at once;
	// a rescan finds the others once these are done.
	defaultMaxPending = 1000
	// defaultRetryDelay is how long a file waits for its next try while the
	// torrent client cannot be reached, about as long as the engine takes
	// at most to notice that it can be again.
	defaultRetryDelay = 30 * time.Second
)

// maxTorrentSize is the largest .torrent file read, as much as the API
// takes in its body.
const maxTorrentSize = 10 << 20

// maxEvents is how many of the last processed files Events reports.
const maxEvents = 100

// Service is what the watch folder needs of the service: it adds the
// torrents, tells which are known and where their files are, and holds the
// settings.
type Service interface {
	// Add adds a torrent saved under dir, relative to the download root.
	Add(ctx context.Context, src service.Source, dir string, paused bool) (service.Torrent, error)
	// Get returns a torrent in any state, or an error matching
	// engine.ErrNotFound.
	Get(ctx context.Context, hash engine.InfoHash) (service.Torrent, error)
	// List returns every torrent, with its Dir and Name: the content of a
	// torrent is Dir/Name.
	List(ctx context.Context) ([]service.Torrent, error)
	// Settings returns the settings, WatchFolder among them.
	Settings(ctx context.Context) (service.Settings, error)
	// SettingsChanged returns a channel closed when the settings next
	// change.
	SettingsChanged() <-chan struct{}
}

var _ Service = (*service.Service)(nil)

// Options configure a Watcher.
type Options struct {
	// DownloadDir is the download root, which is watched. It must exist.
	DownloadDir string
	// Service adds the torrents and holds the settings.
	Service Service
	// Store keeps the files processed.
	Store store.WatchFiles
	// Logger receives every result and the problems of the watching. Nil
	// discards them.
	Logger *slog.Logger

	// The tests set these; zero is the default.
	stableDelay time.Duration            // see defaultStableDelay
	retryDelay  time.Duration            // see defaultRetryDelay
	maxPending  int                      // see defaultMaxPending
	hour        time.Duration            // the unit of RescanIntervalHours
	newNotifier func() (notifier, error) // newInotify
	watchLimit  func() string            // the system's limit of watches
}

// Result is what processing a file did.
type Result string

// The values of Result.
const (
	// ResultAdded: the torrent was added.
	ResultAdded Result = "added"
	// ResultAlreadyExists: the torrent of the file is already in Vela, in
	// any state, so it was not added again.
	ResultAlreadyExists Result = "alreadyExists"
	// ResultInvalid: the file is not a valid .torrent file, or larger than
	// 10 MiB, or Vela refused it.
	ResultInvalid Result = "invalid"
	// ResultSkipped: the file is in the content of a torrent Vela knows.
	ResultSkipped Result = "skipped"
)

// Event is a processed file, as Events reports it.
type Event struct {
	// Path is the file relative to the download root, slash-separated.
	Path string
	// InfoHash is the torrent of the file; zero if it is not known.
	InfoHash engine.InfoHash
	// Result is what processing the file did.
	Result Result
	// Error tells why the file is invalid; empty for the other results.
	Error string
	// Time is when the file was processed, in UTC.
	Time time.Time
}

// Watcher is the watch folder. It runs in a goroutine of its own from New
// to Close, and acts on the settings of the service: it watches only while
// WatchFolder.Enabled is set. It is safe for concurrent use.
type Watcher struct {
	svc    Service
	files  store.WatchFiles
	dir    string   // absolute path of the download root
	root   *os.Root // every file access goes through it
	logger *slog.Logger
	opts   Options

	rescan   chan struct{} // a rescan asked for; one waits at most
	scanning atomic.Bool   // a full scan runs
	cancel   context.CancelFunc
	done     chan struct{} // closed when the loop has returned

	eventsMu sync.Mutex
	events   []Event // the last maxEvents, a ring from next
	next     int
}

// New starts the watch folder; it watches once the settings of the service
// enable it. Close stops it.
func New(opts Options) (*Watcher, error) {
	if opts.stableDelay <= 0 {
		opts.stableDelay = defaultStableDelay
	}
	if opts.maxPending <= 0 {
		opts.maxPending = defaultMaxPending
	}
	if opts.retryDelay <= 0 {
		opts.retryDelay = defaultRetryDelay
	}
	if opts.hour <= 0 {
		opts.hour = time.Hour
	}
	if opts.newNotifier == nil {
		opts.newNotifier = newInotify
	}
	if opts.watchLimit == nil {
		opts.watchLimit = watchLimit
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	dir, err := filepath.Abs(opts.DownloadDir)
	if err != nil {
		return nil, fmt.Errorf("download root %s: %w", opts.DownloadDir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open download root: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w := &Watcher{
		svc:    opts.Service,
		files:  opts.Store,
		dir:    dir,
		root:   root,
		logger: opts.Logger,
		opts:   opts,
		rescan: make(chan struct{}, 1),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go w.run(ctx)
	return w, nil
}

// Close stops the watch folder: it cancels the file being processed or
// the scan running, closes every watch, and waits for them until ctx is
// done. Call it before closing the service.
func (w *Watcher) Close(ctx context.Context) error {
	w.cancel()
	select {
	case <-w.done:
	case <-ctx.Done():
		return fmt.Errorf("watch folder did not stop: %w", ctx.Err())
	}
	if err := w.root.Close(); err != nil {
		return fmt.Errorf("close download root: %w", err)
	}
	return nil
}

// Rescan asks for a look through the whole download root, which runs in
// the background. If one is running already, no second one starts. It
// returns ErrDisabled if the watch folder is off.
func (w *Watcher) Rescan(ctx context.Context) error {
	st, err := w.svc.Settings(ctx)
	if err != nil {
		return fmt.Errorf("rescan: %w", err)
	}
	if !st.WatchFolder.Enabled {
		return ErrDisabled
	}
	if w.scanning.Load() {
		return nil
	}
	select {
	case w.rescan <- struct{}{}:
	default: // one is asked for already
	}
	return nil
}

// Events returns the last 100 files processed since the start, the newest
// first.
func (w *Watcher) Events(context.Context) ([]Event, error) {
	w.eventsMu.Lock()
	defer w.eventsMu.Unlock()
	evs := make([]Event, 0, len(w.events))
	for i := range w.events {
		evs = append(evs, w.events[(w.next-1-i+2*len(w.events))%len(w.events)])
	}
	return evs, nil
}

// record adds an event to those Events reports.
func (w *Watcher) record(ev Event) {
	w.eventsMu.Lock()
	defer w.eventsMu.Unlock()
	if len(w.events) < maxEvents {
		w.events = append(w.events, ev)
		w.next = len(w.events) % maxEvents
		return
	}
	w.events[w.next] = ev
	w.next = (w.next + 1) % maxEvents
}

// run is the loop of the watch folder: every change of the watching, the
// scans and the processing happen here, one at a time.
func (w *Watcher) run(ctx context.Context) {
	defer close(w.done)
	l := newLoop(w)
	defer l.stop()
	changed := w.svc.SettingsChanged()
	l.reload(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			changed = w.svc.SettingsChanged()
			l.reload(ctx)
		case ev, ok := <-l.eventsChan():
			if !ok {
				l.notifierStopped()
				continue
			}
			l.handle(ctx, ev)
		case <-w.rescan:
			if l.set.Enabled {
				l.fullScan(ctx, "requested")
			}
		case <-l.tickerChan():
			l.fullScan(ctx, "interval")
		case <-l.timer.C:
			l.processDue(ctx)
		}
	}
}

// sortedKeys returns the keys of m in order, for logs that do not change
// from run to run.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
