package qbittorrent

import (
	"cmp"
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

// Name is the name of the engine, in the configuration and in Info.
const Name = "qbittorrent"

// DefaultTag is the tag of the torrents vela adds, if Options has none.
const DefaultTag = "vela"

const (
	// defaultSettleTime is how long after a command the state qBittorrent
	// reports may still be the one before it: it refreshes the states every
	// 1.5 seconds, later on a busy machine.
	defaultSettleTime = 5 * time.Second
	// defaultPollInterval is how often the engine asks for what changed,
	// and looks for the magnet links and trackers that need work.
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

	// For tests: defaultSettleTime, defaultPollInterval and
	// defaultTrackerInterval.
	settleTime      time.Duration
	pollInterval    time.Duration
	trackerInterval time.Duration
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
// machine. It knows only the torrents that were added to it; those that
// qBittorrent kept from an earlier run have its tag, and Add takes them over
// (see reconcile.go).
//
// qBittorrent reports a state up to seconds after the command that caused
// it, and does not tell who stopped a torrent. So the engine remembers what
// it was asked for (paused, stopped by an error) and combines that with the
// report; see status.go.
//
// Get and List answer from a snapshot of the reports, which a goroutine keeps
// up to date (see sync.go). The other methods ask qBittorrent.
type Engine struct {
	client *qbt.Client
	tag    string
	prefs  PreferenceSettings
	logger *slog.Logger

	settle          time.Duration
	trackerInterval time.Duration

	// rid is the ID of the last reply of sync/maindata, for the next
	// request; only sync uses it.
	rid int64

	// limitsMu is held while the rate limits are set. limits are the last
	// ones, nil until SetRateLimits.
	limitsMu sync.Mutex
	limits   *engine.RateLimits

	mu       sync.Mutex
	torrents map[engine.InfoHash]*entry
	order    []*entry // in the order they were added
	closed   bool
	// available tells whether qBittorrent answered the last time.
	available bool
	// version is the version qBittorrent reported at the last connect.
	version  string
	snapshot snapshot
	// foreign counts the torrents Add refused as they are in qBittorrent
	// without the tag.
	foreign int

	stop      context.CancelFunc // stops the goroutines
	running   sync.WaitGroup     // the goroutines
	closeOnce sync.Once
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
	// adopted is set if Add took the torrent over from qBittorrent, and
	// misplaced if it was saved in another directory there: that is err, and
	// the torrent is not started until its location is set back.
	adopted   bool
	misplaced bool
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

	// report is what qBittorrent last reported of the torrent; nil once it
	// is gone from there. It is changed in place under Engine.mu.
	report *qbt.Torrent
	// uploaded is the most bytes ever reported as uploaded: after a crash
	// qBittorrent goes on from the count it saved last, but
	// engine.Status.BytesUploaded must not shrink. A torrent removed in the
	// WebUI and added there again counts from zero: that comes on top of
	// uploadedBefore, what uploaded was then. addedOn, when qBittorrent says
	// it was added, tells it from one that was only away for a while.
	uploaded       int64
	uploadedBefore int64
	addedOn        int64
	// missingSince is when a snapshot first did not have the torrent, zero
	// if the last one has it.
	missingSince time.Time
	// trackerMessage is why no tracker of the torrent works, as far as
	// known, and trackersAsked when the trackers were last asked for.
	trackerMessage string
	trackersAsked  time.Time
}

// countUpload takes the uploaded bytes from a report t of the torrent.
func (s *entryState) countUpload(t *qbt.Torrent) {
	if t.AddedOn != 0 && t.AddedOn != s.addedOn {
		if s.addedOn != 0 {
			s.uploadedBefore = s.uploaded
		}
		s.addedOn = t.AddedOn
	}
	s.uploaded = max(s.uploaded, s.uploadedBefore+t.Uploaded)
}

// identify notes the ID of the torrent from a report t of it. One without
// the metadata, which may be older, does not replace a final ID.
func (s *entryState) identify(t qbt.Torrent) {
	known := hasMetadata(t)
	if s.idFinal && !known {
		return
	}
	if id, err := engine.ParseInfoHash(t.Hash); err == nil {
		s.id, s.idFinal = id, known
	}
}

// pendingWork is the part of an AddRequest that needs the files of the
// torrent.
type pendingWork struct {
	skip      []int
	completed bool
	// checked tells that qBittorrent knows what it has of the data, so a
	// completed torrent needs no check when it stays paused.
	checked bool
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
		client:          client,
		tag:             tag,
		prefs:           opts.Preferences,
		logger:          logger,
		settle:          cmp.Or(opts.settleTime, defaultSettleTime),
		trackerInterval: cmp.Or(opts.trackerInterval, defaultTrackerInterval),
		torrents:        make(map[engine.InfoHash]*entry),
	}
	interval := cmp.Or(opts.pollInterval, defaultPollInterval)

	versions, err := e.connect(ctx)
	if err == nil {
		err = e.sync(ctx, false)
	}
	if err != nil {
		e.logout()
		return nil, err
	}
	runCtx, stop := context.WithCancel(context.Background())
	e.stop = stop
	for _, loop := range []func(context.Context, time.Duration){e.syncLoop, e.watchMetadata, e.watchTrackers} {
		e.running.Go(func() { loop(runCtx, interval) })
	}
	logger.Info("qbittorrent engine started", "version", versions.App, "webapi", versions.WebAPI, "tag", tag)
	return e, nil
}

// connect logs in and prepares qBittorrent, also again after it was down.
func (e *Engine) connect(ctx context.Context) (qbt.Versions, error) {
	versions, err := e.client.Connect(ctx)
	if err != nil {
		return versions, fmt.Errorf("connect to qbittorrent: %w", err)
	}
	e.setVersion(versions.App)
	if err := enforcePreferences(ctx, e.client, e.prefs, e.logger); err != nil {
		return versions, err
	}
	if err := disableAltSpeedMode(ctx, e.client, e.logger); err != nil {
		return versions, err
	}
	// qBittorrent keeps the limits, but may have been killed before it
	// saved them.
	e.limitsMu.Lock()
	defer e.limitsMu.Unlock()
	if e.limits == nil {
		return versions, nil
	}
	return versions, e.setLimits(ctx, *e.limits)
}

// setVersion notes the version of qBittorrent. If it is a new one, e.g. after
// an update of qBittorrent, and should not be used, that is logged.
func (e *Engine) setVersion(version string) {
	e.mu.Lock()
	changed := version != e.version
	e.version = version
	e.mu.Unlock()
	if warning := versionWarning(version); changed && warning != "" {
		e.logger.Warn("this version of qbittorrent should not be used", "version", version, "reason", warning)
	}
}

// Info returns the version qBittorrent reported when the engine last
// connected to it, with a warning if nCore does not accept it.
func (e *Engine) Info() engine.Info {
	e.mu.Lock()
	defer e.mu.Unlock()
	return engine.Info{Name: Name, Version: e.version, Warning: versionWarning(e.version)}
}

// Available reports whether qBittorrent answered the last time it was asked
// for the state of the torrents.
func (e *Engine) Available() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.closed && e.available
}

// Close stops the engine and logs out. qBittorrent goes on running, with its
// torrents.
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		e.mu.Unlock()
		e.stop()
		e.running.Wait()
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

// lookup is lookupLocked for a method that asks qBittorrent.
func (e *Engine) lookup(ctx context.Context, hash engine.InfoHash) (*entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	ent, err := e.lookupLocked(hash)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return ent, e.reachable()
}

// reachable returns engine.ErrUnavailable while qBittorrent is down, for the
// methods that need it: they fail at once then, not after a timeout, and do
// not reach one that is back but not prepared yet.
func (e *Engine) reachable() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.closed:
		return engine.ErrClosed
	case !e.available:
		return engine.ErrUnavailable
	}
	return nil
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

// report returns what qBittorrent reports of ent now, and whether it has it.
func (e *Engine) report(ctx context.Context, ent *entry) (qbt.Torrent, bool, error) {
	t, found, err := e.find(ctx, e.state(ent).id, ent.hash)
	if found {
		e.update(ent, func(s *entryState) { s.identify(t) })
	}
	return t, found, err
}

// find returns the torrent in qBittorrent with the v1 info hash hash, whoever
// added it. id is the ID to try first; that of a hybrid torrent is not its v1
// hash, so if it is not found, it is looked for among all torrents. It
// returns false if there is none.
func (e *Engine) find(ctx context.Context, id, hash engine.InfoHash) (qbt.Torrent, bool, error) {
	for _, filter := range []qbt.InfoFilter{{Hashes: []engine.InfoHash{id}}, {}} {
		list, err := e.client.Torrents(ctx, filter)
		if err != nil {
			return qbt.Torrent{}, false, err
		}
		for _, t := range list {
			if isTorrent(t, hash) {
				return t, true, nil
			}
		}
	}
	return qbt.Torrent{}, false, nil
}

// engineError makes the error of a call match engine.ErrUnavailable if
// qBittorrent did not answer or did not let vela in.
func engineError(err error) error {
	if errors.Is(err, qbt.ErrUnreachable) || errors.Is(err, qbt.ErrLoginFailed) || errors.Is(err, qbt.ErrBanned) {
		return fmt.Errorf("%w: %w", engine.ErrUnavailable, err)
	}
	return err
}

// isTorrent tells whether t is the torrent with the v1 info hash.
func isTorrent(t qbt.Torrent, hash engine.InfoHash) bool {
	return t.Hash == hash.String() || t.InfohashV1 == hash.String()
}

// errGone is the error of a torrent that qBittorrent does not have any more.
var errGone = errors.New("the torrent is gone from qbittorrent: it was removed there, not by vela")
