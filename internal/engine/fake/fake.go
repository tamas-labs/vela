// Package fake is an in-memory engine.Engine for the tests of the service and
// the API. It downloads nothing: torrents stay in the state Add and the
// Pause/Resume calls leave them in, unless a test changes them with Update.
package fake

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
}

type torrent struct {
	status      engine.Status
	hasMetadata bool
}

var _ engine.Engine = (*Engine)(nil)

// errClosed is returned by every method after Close.
var errClosed = errors.New("fake engine: closed")

// New returns an empty engine.
func New() *Engine {
	return &Engine{torrents: make(map[engine.InfoHash]*torrent)}
}

// Add parses the magnet link or .torrent file and adds the torrent. A magnet
// starts in StateMetadata, a .torrent file in StateDownloading, either in
// StatePaused if req.Paused is set.
func (e *Engine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return engine.Status{}, err
	}
	if err := req.Validate(); err != nil {
		return engine.Status{}, err
	}

	t := &torrent{status: engine.Status{SavePath: req.SavePath}}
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
	}
	t.status.State = t.runningState()
	if req.Paused {
		t.status.State = engine.StatePaused
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return engine.Status{}, errClosed
	}
	if _, ok := e.torrents[t.status.InfoHash]; ok {
		return engine.Status{}, fmt.Errorf("add %s: %w", t.status.InfoHash, engine.ErrAlreadyExists)
	}
	t.status.AddedAt = time.Now()
	e.torrents[t.status.InfoHash] = t
	e.order = append(e.order, t.status.InfoHash)
	return t.status, nil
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
		return nil, errClosed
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
		return nil, errClosed
	}
	list := make([]engine.Status, 0, len(e.order))
	for _, hash := range e.order {
		list = append(list, e.torrents[hash].status)
	}
	return list, nil
}

// Pause puts the torrent in StatePaused and zeroes its rates.
func (e *Engine) Pause(ctx context.Context, hash engine.InfoHash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return err
	}
	t.status.State = engine.StatePaused
	t.status.DownloadRate, t.status.UploadRate = 0, 0
	return nil
}

// Resume puts a paused torrent back in the state that matches its metadata
// and progress. Other states are left alone.
func (e *Engine) Resume(ctx context.Context, hash engine.InfoHash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return err
	}
	if t.status.State == engine.StatePaused {
		t.status.State = t.runningState()
	}
	return nil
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
// its metadata from then on.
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
