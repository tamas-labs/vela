package fake

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// Engine is the in-memory engine. The zero value is not usable; call New.
type Engine struct {
	mu       sync.Mutex
	torrents map[engine.InfoHash]*torrent
	order    []engine.InfoHash // in the order added
	closed   bool
	limits   engine.RateLimits // set by SetRateLimits
}

type torrent struct {
	status      engine.Status
	hasMetadata bool
	metainfo    []byte // the .torrent file; nil until the metadata is there
	files       []file // the files of the metadata
	completed   bool   // AddRequest.Completed
	// paused is set by Pause and AddRequest.Paused, and cleared by Resume:
	// a torrent in StateError keeps it, so Verify knows to stay paused.
	paused   bool
	verifies int // the calls of Verify
}

var _ engine.Engine = (*Engine)(nil)

// New returns an empty engine.
func New() *Engine {
	return &Engine{torrents: make(map[engine.InfoHash]*torrent)}
}

// Add parses the magnet link or .torrent file and adds the torrent. A magnet
// starts in StateMetadata, a .torrent file in StateDownloading, either in
// StatePaused if req.Paused is set.
//
// With req.Completed the files are checked once the metadata is there: for a
// .torrent file in Add, for a magnet link in GotMetadata. If every file is
// under SavePath with its length, every byte counts as downloaded and the
// torrent seeds (unless paused); if not, it goes to StateError until Resume.
func (e *Engine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return engine.Status{}, err
	}
	if err := req.Validate(); err != nil {
		return engine.Status{}, err
	}

	t := &torrent{status: engine.Status{SavePath: req.SavePath}, completed: req.Completed, paused: req.Paused}
	if req.Magnet != "" {
		hash, name, err := parseMagnet(req.Magnet)
		if err != nil {
			return engine.Status{}, err
		}
		t.status.InfoHash, t.status.Name = hash, name
	} else {
		meta, err := parseTorrent(req.Torrent)
		if err != nil {
			return engine.Status{}, err
		}
		t.status.InfoHash, t.status.Name, t.status.Size = meta.hash, meta.name, meta.size
		t.hasMetadata = true
		t.metainfo = bytes.Clone(req.Torrent)
		t.files = meta.files
	}
	t.status.State = t.runningState()
	if req.Paused {
		t.status.State = engine.StatePaused
	}
	if t.completed && t.hasMetadata {
		t.checkFiles()
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return engine.Status{}, engine.ErrClosed
	}
	if _, ok := e.torrents[t.status.InfoHash]; ok {
		return engine.Status{}, fmt.Errorf("add %s: %w", t.status.InfoHash, engine.ErrAlreadyExists)
	}
	t.status.AddedAt = req.AddedAt
	if t.status.AddedAt.IsZero() {
		t.status.AddedAt = time.Now()
	}
	e.torrents[t.status.InfoHash] = t
	e.order = append(e.order, t.status.InfoHash)
	return t.status, nil
}

// checkFiles checks the files of a completed torrent: if they are all there,
// so is every byte; if not, the torrent goes to StateError.
func (t *torrent) checkFiles() {
	if err := missingFiles(t.status.SavePath, t.files); err != nil {
		t.status.State = engine.StateError
		t.status.Error = err.Error()
		return
	}
	t.status.BytesCompleted = t.status.Size
	if t.status.Size > 0 {
		t.status.Progress = 1
	}
	if t.status.State != engine.StatePaused {
		t.status.State = t.runningState()
	}
}

// runningState is the state of a torrent that is not paused.
func (t *torrent) runningState() engine.State {
	switch {
	case !t.hasMetadata:
		return engine.StateMetadata
	case t.status.Size > 0 && t.status.BytesCompleted >= t.status.Size:
		return engine.StateSeeding
	default:
		return engine.StateDownloading
	}
}

// lookup returns the torrent with the given hash. The caller holds e.mu.
func (e *Engine) lookup(ctx context.Context, hash engine.InfoHash) (*torrent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.closed {
		return nil, engine.ErrClosed
	}
	t, ok := e.torrents[hash]
	if !ok {
		return nil, fmt.Errorf("%s: %w", hash, engine.ErrNotFound)
	}
	return t, nil
}

// Get returns the status of one torrent.
func (e *Engine) Get(ctx context.Context, hash engine.InfoHash) (engine.Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return engine.Status{}, err
	}
	return t.status, nil
}

// List returns every torrent in the order added.
func (e *Engine) List(ctx context.Context) ([]engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, engine.ErrClosed
	}
	list := make([]engine.Status, 0, len(e.order))
	for _, hash := range e.order {
		list = append(list, e.torrents[hash].status)
	}
	return list, nil
}

// Pause puts the torrent in StatePaused and zeroes its rates. A torrent in
// StateError stays in it, with its Error, as in the real engine; Resume
// starts it either way.
func (e *Engine) Pause(ctx context.Context, hash engine.InfoHash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return err
	}
	if t.status.State != engine.StateError {
		t.status.State = engine.StatePaused
	}
	t.paused = true
	t.status.DownloadRate, t.status.UploadRate = 0, 0
	return nil
}

// Resume puts a paused torrent, or one in StateError, back in the state that
// matches its metadata and progress, and clears its error. Other states are
// left alone.
func (e *Engine) Resume(ctx context.Context, hash engine.InfoHash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return err
	}
	if t.status.State == engine.StatePaused || t.status.State == engine.StateError {
		t.status.State, t.status.Error = t.runningState(), ""
	}
	t.paused = false
	return nil
}

// Verify clears the error of a torrent in StateError, which goes back to
// StatePaused if it was paused and otherwise to the state of its metadata
// and progress. The fake has no data to check, so the check ends at once
// and the progress stays: a test that wants the check to find missing data
// lowers BytesCompleted with Update. Verifies counts the calls.
func (e *Engine) Verify(ctx context.Context, hash engine.InfoHash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return err
	}
	t.verifies++
	if t.status.State != engine.StateError {
		return nil
	}
	t.status.Error = ""
	if t.paused {
		t.status.State = engine.StatePaused
	} else {
		t.status.State = t.runningState()
	}
	return nil
}

// Verifies returns how many times Verify was called for the torrent; 0 for
// an unknown one.
func (e *Engine) Verifies(hash engine.InfoHash) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t, ok := e.torrents[hash]; ok {
		return t.verifies
	}
	return 0
}

// Remove drops the torrent. The fake has no files, so deleteFiles changes
// nothing.
func (e *Engine) Remove(ctx context.Context, hash engine.InfoHash, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.lookup(ctx, hash); err != nil {
		return err
	}
	delete(e.torrents, hash)
	e.order = slices.DeleteFunc(e.order, func(h engine.InfoHash) bool { return h == hash })
	return nil
}

// MetaInfo returns the .torrent file the torrent was added with or got with
// GotMetadata; nil before that.
func (e *Engine) MetaInfo(ctx context.Context, hash engine.InfoHash) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(t.metainfo), nil
}

// Files returns the files of the torrent's metadata, without padding files;
// an empty list until the metadata is there. The fake downloads in order:
// the bytes of Status.BytesCompleted fill the files from the first on.
func (e *Engine) Files(ctx context.Context, hash engine.InfoHash) ([]engine.File, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return nil, err
	}
	list := make([]engine.File, 0, len(t.files))
	left := t.status.BytesCompleted
	for _, f := range t.files {
		done := min(f.length, max(left, 0))
		left -= f.length
		if f.padding {
			continue
		}
		list = append(list, engine.File{Path: strings.Join(f.path, "/"), Size: f.length, BytesCompleted: done})
	}
	return list, nil
}

// GotMetadata lets a test deliver the metadata of a magnet link, as a peer
// would: data is a .torrent file with the torrent's info hash (see
// enginetest.Torrent). The torrent takes its name and size, MetaInfo returns
// data, and a torrent in StateMetadata goes on to StateDownloading. The files
// of a torrent added with AddRequest.Completed are checked, as in Add.
func (e *Engine) GotMetadata(hash engine.InfoHash, data []byte) error {
	meta, err := parseTorrent(data)
	if err != nil {
		return err
	}
	if meta.hash != hash {
		return fmt.Errorf("%w: the .torrent file is of %s, not %s", engine.ErrInvalidInput, meta.hash, hash)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(context.Background(), hash)
	if err != nil {
		return err
	}
	t.hasMetadata = true
	t.metainfo = bytes.Clone(data)
	t.files = meta.files
	t.status.Name, t.status.Size = meta.name, meta.size
	if t.status.State == engine.StateMetadata {
		t.status.State = t.runningState()
	}
	if t.completed {
		t.checkFiles()
	}
	return nil
}

// Close empties the engine; every later call fails.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	e.torrents, e.order = nil, nil
	return nil
}

// Update lets a test change a torrent, e.g. to simulate progress, finishing,
// or an error. fn gets a copy of the status; the InfoHash, SavePath and
// AddedAt it sets are ignored. If fn sets a Size, the torrent counts as having
// its metadata from then on, but MetaInfo stays nil: use GotMetadata for a
// magnet whose metainfo matters.
func (e *Engine) Update(hash engine.InfoHash, fn func(*engine.Status)) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(context.Background(), hash)
	if err != nil {
		return err
	}
	st := t.status
	fn(&st)
	st.InfoHash, st.SavePath, st.AddedAt = t.status.InfoHash, t.status.SavePath, t.status.AddedAt
	if st.Size > 0 {
		t.hasMetadata = true
	}
	t.status = st
	return nil
}

// SetRateLimits notes the limits, for RateLimits; the fake engine moves no
// data, so they limit nothing.
func (e *Engine) SetRateLimits(ctx context.Context, limits engine.RateLimits) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := limits.Validate(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return engine.ErrClosed
	}
	e.limits = limits
	return nil
}

// RateLimits returns the limits last set by SetRateLimits.
func (e *Engine) RateLimits() engine.RateLimits {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.limits
}
