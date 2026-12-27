package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// DefaultTag is the tag of the torrents vela adds, if Options has none.
const DefaultTag = "vela"

const (
	// defaultSettleTime is how long after a command the state qBittorrent
	// reports may still be the one before it: it refreshes the states every
	// 1.5 seconds, later on a busy machine.
	defaultSettleTime = 5 * time.Second
	// defaultPollInterval is how often the engine looks whether a magnet
	// link that needs work has its metadata.
	defaultPollInterval = time.Second
	// addTimeout bounds the wait for a torrent to appear in qBittorrent.
	addTimeout = 10 * time.Second
	// addPollInterval is how often Add looks for it.
	addPollInterval = 50 * time.Millisecond
	// cleanupTimeout bounds what the engine still does once the caller's
	// context may be over: undoing an Add, logging out.
	cleanupTimeout = 10 * time.Second
)

// Options configures the engine.
type Options struct {
	// URL is the address of qBittorrent's WebUI, e.g. http://127.0.0.1:8081.
	URL string
	// Username and Password are the login of the WebUI.
	Username string
	Password string
	// Tag is given to every torrent the engine adds; empty means DefaultTag.
	Tag string
	// Preferences are the values for the preferences New enforces.
	Preferences PreferenceSettings
	// Logger receives the engine's events; nil discards them.
	Logger *slog.Logger

	// For tests: defaultSettleTime and defaultPollInterval.
	settleTime   time.Duration
	pollInterval time.Duration
}

// LogValue logs the options with the password redacted.
func (o Options) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Any("Client", o.clientOptions()),
		slog.String("Tag", o.Tag),
		slog.Any("Preferences", o.Preferences),
	)
}

func (o Options) clientOptions() qbt.Options {
	return qbt.Options{URL: o.URL, Username: o.Username, Password: o.Password, Logger: o.Logger}
}

// Engine implements engine.Engine with a qBittorrent that runs on this
// machine. It knows only the torrents it added itself.
//
// qBittorrent reports a state up to seconds after the command that caused
// it, and does not tell who stopped a torrent. So the engine remembers what
// it was asked for (paused, stopped by an error) and combines that with the
// report; see status.go.
type Engine struct {
	client *qbt.Client
	tag    string
	logger *slog.Logger
	settle time.Duration

	mu       sync.Mutex
	torrents map[engine.InfoHash]*entry
	order    []*entry // in the order they were added
	closed   bool

	stopWatcher context.CancelFunc
	watcherDone chan struct{}
	closeOnce   sync.Once
}

var _ engine.Engine = (*Engine)(nil)

// entry is a torrent the engine has added.
type entry struct {
	hash     engine.InfoHash
	savePath string
	addedAt  time.Time
	// name is the name from the .torrent file, or the display name of the
	// magnet link, which counts until the metadata is there.
	name   string
	magnet bool

	// op is held by a method while it changes the torrent in qBittorrent,
	// so two of them do not mix. It is taken before Engine.mu, never while
	// holding it.
	op sync.Mutex

	// entryState is guarded by Engine.mu.
	entryState
}

// entryState is what the engine remembers of a torrent, for its status.
type entryState struct {
	// ready is set once Add has finished; until then the torrent only
	// reserves its hash.
	ready   bool
	removed bool
	paused  bool
	// id identifies the torrent in the WebAPI. It differs from entry.hash
	// for a hybrid torrent: qBittorrent uses the start of its v2 hash, for a
	// magnet link from when it has the metadata. idFinal is set once id
	// does not change any more.
	id      engine.InfoHash
	idFinal bool
	// err is the error the engine itself stopped the torrent with.
	err string
	// pending is the work left for when a magnet link has its metadata; nil
	// if there is none.
	pending *pendingWork
	// changed is when the torrent was last started, stopped or checked, and
	// checked when Verify last had it checked.
	changed time.Time
	checked time.Time
	// selection is the size of the selected files as SetFileSelection found
	// it, for the time that qBittorrent still reports the old one.
	selection selection
}

// pendingWork is the part of an AddRequest that needs the files of the
// torrent.
type pendingWork struct {
	skip      []int
	completed bool
	// failed is set once a failure was logged, so that it is logged once.
	failed bool
}

// selection is the total size of the selected files, and how much of them
// is downloaded, at the time at.
type selection struct {
	at              time.Time
	size, completed int64
	// added is set if Add made the selection. What is downloaded then
	// starts from zero, so a report with the right size is not outdated.
	added bool
}

// New connects to qBittorrent, checks its version, and enforces the
// preferences vela needs. Close logs out; it does not stop qBittorrent.
func New(ctx context.Context, opts Options) (*Engine, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	tag := opts.Tag
	if tag == "" {
		tag = DefaultTag
	}
	if strings.Contains(tag, ",") || strings.TrimSpace(tag) != tag {
		return nil, fmt.Errorf("qbittorrent engine: tag %q is invalid: it holds a comma, or starts or ends with a space", tag)
	}
	client, err := qbt.New(opts.clientOptions())
	if err != nil {
		return nil, err
	}
	e := &Engine{
		client:      client,
		tag:         tag,
		logger:      logger,
		settle:      opts.settleTime,
		torrents:    make(map[engine.InfoHash]*entry),
		watcherDone: make(chan struct{}),
	}
	if e.settle <= 0 {
		e.settle = defaultSettleTime
	}
	interval := opts.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}

	versions, err := e.connect(ctx, opts.Preferences)
	if err != nil {
		e.logout()
		return nil, err
	}
	watchCtx, stop := context.WithCancel(context.Background())
	e.stopWatcher = stop
	go func() {
		defer close(e.watcherDone)
		e.watchMetadata(watchCtx, interval)
	}()
	logger.Info("qbittorrent engine started", "version", versions.App, "webapi", versions.WebAPI, "tag", tag)
	return e, nil
}

// connect logs in and prepares qBittorrent.
func (e *Engine) connect(ctx context.Context, prefs PreferenceSettings) (qbt.Versions, error) {
	versions, err := e.client.Connect(ctx)
	if err != nil {
		return versions, fmt.Errorf("connect to qbittorrent: %w", err)
	}
	if err := enforcePreferences(ctx, e.client, prefs, e.logger); err != nil {
		return versions, err
	}
	return versions, disableAltSpeedMode(ctx, e.client, e.logger)
}

// Close stops the engine and logs out. qBittorrent goes on running, with its
// torrents.
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		e.mu.Unlock()
		e.stopWatcher()
		<-e.watcherDone
		e.logout()
	})
	return nil
}

// logout ends the session. A failure is no more than a session that times
// out by itself, e.g. as qBittorrent was stopped first.
func (e *Engine) logout() {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if err := e.client.Logout(ctx); err != nil {
		e.logger.Debug("logging out of qbittorrent failed", "err", err)
	}
}

// lookupLocked returns the entry of hash; the caller holds e.mu.
func (e *Engine) lookupLocked(hash engine.InfoHash) (*entry, error) {
	if e.closed {
		return nil, engine.ErrClosed
	}
	ent, ok := e.torrents[hash]
	if !ok || !ent.ready {
		return nil, fmt.Errorf("%w: %s", engine.ErrNotFound, hash)
	}
	return ent, nil
}

// lookup is lookupLocked for a method that only reads.
func (e *Engine) lookup(ctx context.Context, hash engine.InfoHash) (*entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lookupLocked(hash)
}

// begin returns the entry of hash for a method that changes it, with its op
// lock held; the caller unlocks it.
func (e *Engine) begin(ctx context.Context, hash engine.InfoHash) (*entry, error) {
	ent, err := e.lookup(ctx, hash)
	if err != nil {
		return nil, err
	}
	ent.op.Lock()
	// It may have been removed, or the engine closed, in the meantime.
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.closed:
		err = engine.ErrClosed
	case ent.removed:
		err = fmt.Errorf("%w: %s", engine.ErrNotFound, hash)
	default:
		return ent, nil
	}
	ent.op.Unlock()
	return nil, err
}

// update changes the state of ent under e.mu.
func (e *Engine) update(ent *entry, f func(*entryState)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f(&ent.entryState)
}

// state returns a copy of the state of ent.
func (e *Engine) state(ent *entry) entryState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return ent.entryState
}

// forget takes ent out of the engine.
func (e *Engine) forget(ent *entry) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ent.removed = true
	delete(e.torrents, ent.hash)
	e.order = slices.DeleteFunc(e.order, func(other *entry) bool { return other == ent })
}

// currentID returns the ID of the torrent in the WebAPI. That of a magnet
// link can have changed since the last report, and qBittorrent ignores a
// command for an ID it does not know, so then it is asked for first.
func (e *Engine) currentID(ctx context.Context, ent *entry) (engine.InfoHash, error) {
	if s := e.state(ent); s.idFinal {
		return s.id, nil
	}
	if _, _, err := e.report(ctx, ent); err != nil {
		return engine.InfoHash{}, err
	}
	return e.state(ent).id, nil
}

// find returns the torrent in qBittorrent, whoever added it, by its v1 info
// hash. It returns false if there is none.
func (e *Engine) find(ctx context.Context, hash engine.InfoHash) (qbt.Torrent, bool, error) {
	list, err := e.client.Torrents(ctx, qbt.InfoFilter{Hashes: []engine.InfoHash{hash}})
	if err != nil {
		return qbt.Torrent{}, false, err
	}
	if len(list) == 0 {
		// A hybrid torrent is not found by its v1 hash.
		if list, err = e.client.Torrents(ctx, qbt.InfoFilter{}); err != nil {
			return qbt.Torrent{}, false, err
		}
	}
	for _, t := range list {
		if isTorrent(t, hash) {
			return t, true, nil
		}
	}
	return qbt.Torrent{}, false, nil
}

// isTorrent tells whether t is the torrent with the v1 info hash.
func isTorrent(t qbt.Torrent, hash engine.InfoHash) bool {
	return t.Hash == hash.String() || t.InfohashV1 == hash.String()
}

// errGone is the error of a torrent that qBittorrent does not have any more.
var errGone = errors.New("the torrent is gone from qbittorrent: it was removed there, not by vela")
