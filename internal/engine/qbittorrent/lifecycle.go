package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// callError adds to the error of a call what it was for. A torrent that
// qBittorrent does not know is one that was removed there: the engine still
// has it, so the error does not match engine.ErrNotFound.
func callError(what string, hash engine.InfoHash, err error) error {
	if errors.Is(err, qbt.ErrNotFound) {
		err = errGone
	}
	return fmt.Errorf("%s %s: %w", what, hash, engineError(err))
}

// Pause stops the torrent. One stopped by an error keeps its error.
func (e *Engine) Pause(ctx context.Context, hash engine.InfoHash) error {
	ent, err := e.begin(ctx, hash)
	if err != nil {
		return err
	}
	defer ent.op.Unlock()
	id, err := e.currentID(ctx, ent)
	if err != nil {
		return callError("pause", hash, err)
	}
	if err := e.client.Stop(ctx, id); err != nil {
		return callError("pause", hash, err)
	}
	e.update(ent, func(s *entryState) { s.paused = true })
	return nil
}

// Resume starts the torrent and clears its error; qBittorrent clears its own
// errors when a torrent is started.
func (e *Engine) Resume(ctx context.Context, hash engine.InfoHash) error {
	ent, err := e.begin(ctx, hash)
	if err != nil {
		return err
	}
	defer ent.op.Unlock()
	if e.state(ent).misplaced {
		if ok, err := e.resumeMisplaced(ctx, ent); err != nil {
			return callError("resume", hash, err)
		} else if !ok {
			return nil
		}
	}
	id, err := e.currentID(ctx, ent)
	if err != nil {
		return callError("resume", hash, err)
	}
	if err := e.client.Start(ctx, id); err != nil {
		return callError("resume", hash, err)
	}
	now := time.Now()
	e.update(ent, func(s *entryState) { s.paused, s.err, s.changed = false, "", now })
	return nil
}

// Verify has qBittorrent check the data again. A paused torrent stays
// stopped after the check. Another one is started first, as it may be
// stopped by an error: a check of a stopped torrent stops it again at its
// end.
func (e *Engine) Verify(ctx context.Context, hash engine.InfoHash) error {
	ent, err := e.begin(ctx, hash)
	if err != nil {
		return err
	}
	defer ent.op.Unlock()
	t, found, err := e.report(ctx, ent)
	if err == nil && !found {
		err = errGone
	}
	if err == nil {
		err = e.stillMisplaced(ent, t)
	}
	if err != nil {
		return callError("verify", hash, err)
	}
	id := e.state(ent).id
	if !e.state(ent).paused {
		if err := e.client.Start(ctx, id); err != nil {
			return callError("verify", hash, err)
		}
	}
	now := time.Now()
	if hasMetadata(t) {
		// From here the data is not known to be complete.
		e.update(ent, func(s *entryState) { s.checked = now })
		if err := e.client.Recheck(ctx, id); err != nil {
			return callError("verify", hash, err)
		}
	}
	e.update(ent, func(s *entryState) { s.err, s.changed = "", now })
	return nil
}

// Remove takes the torrent out of qBittorrent, which deletes the files, with
// deleteFiles, in the background. If the torrent is saved in another directory
// than vela has it, e.g. as it was moved in the WebUI, its files stay: the
// caller did not mean, nor check, that one.
func (e *Engine) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	ent, err := e.begin(ctx, hash)
	if err != nil {
		return err
	}
	defer ent.op.Unlock()
	t, found, err := e.report(ctx, ent)
	if err != nil {
		return callError("remove", hash, err)
	}
	if found && deleteFiles {
		if err := ent.placeError(t); err != nil {
			e.logger.Warn("the files of a removed torrent are not deleted", "hash", hash, "err", err)
			deleteFiles = false
		}
	}
	if !found && deleteFiles {
		e.logger.Warn("the files of a removed torrent are not deleted", "hash", hash, "save_path", ent.savePath, "err", errGone)
	}
	if err := e.client.Delete(ctx, deleteFiles, e.state(ent).id); err != nil {
		return callError("remove", hash, err)
	}
	e.forget(ent)
	e.logger.Info("torrent removed", "hash", hash, "delete_files", deleteFiles)
	return nil
}

// MetaInfo returns the .torrent file of the torrent, nil until the metadata
// is there.
func (e *Engine) MetaInfo(ctx context.Context, hash engine.InfoHash) ([]byte, error) {
	ent, err := e.lookup(ctx, hash)
	if err != nil {
		return nil, err
	}
	id, err := e.currentID(ctx, ent)
	if err != nil {
		return nil, callError("export", hash, err)
	}
	data, err := e.client.Export(ctx, id)
	if status := (*qbt.StatusError)(nil); errors.As(err, &status) && status.Code == http.StatusConflict {
		return nil, nil
	}
	if err != nil {
		return nil, callError("export", hash, err)
	}
	return data, nil
}

// SetRateLimits sets the global rate limits of qBittorrent.
func (e *Engine) SetRateLimits(ctx context.Context, limits engine.RateLimits) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := limits.Validate(); err != nil {
		return err
	}
	if err := e.reachable(); err != nil {
		return err
	}
	e.limitsMu.Lock()
	defer e.limitsMu.Unlock()
	if err := e.setLimits(ctx, limits); err != nil {
		return engineError(err)
	}
	e.limits = &limits
	return nil
}

// setLimits sends the rate limits. The caller holds e.limitsMu.
func (e *Engine) setLimits(ctx context.Context, limits engine.RateLimits) error {
	if err := e.client.SetDownloadLimit(ctx, limits.Download); err != nil {
		return fmt.Errorf("set the download rate limit: %w", err)
	}
	if err := e.client.SetUploadLimit(ctx, limits.Upload); err != nil {
		return fmt.Errorf("set the upload rate limit: %w", err)
	}
	return nil
}

// watchMetadata looks, every interval, whether a magnet link with work left
// from Add has its metadata in the snapshot, and does that work. It returns
// when ctx is cancelled.
func (e *Engine) watchMetadata(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var ready []*entry
		e.mu.Lock()
		for _, ent := range e.order {
			if e.available && ent.pending != nil && ent.report != nil && hasMetadata(*ent.report) {
				ready = append(ready, ent)
			}
		}
		e.mu.Unlock()
		for _, ent := range ready {
			e.finishPending(ctx, ent)
		}
	}
}

// finishPending does the work left from Add for a magnet link that has its
// metadata now. If it fails, the next round tries again.
func (e *Engine) finishPending(ctx context.Context, ent *entry) {
	ent.op.Lock()
	defer ent.op.Unlock()
	state := e.state(ent)
	if state.removed || state.pending == nil {
		return
	}
	if err := e.prepare(ctx, ent, state.pending); err != nil && ctx.Err() == nil && !state.pending.failed {
		e.logger.Warn("preparing a torrent failed, trying again", "hash", ent.hash, "err", err)
		e.update(ent, func(s *entryState) {
			w := *s.pending
			w.failed = true
			s.pending = &w
		})
	}
}
