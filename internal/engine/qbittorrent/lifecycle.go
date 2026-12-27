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
	return fmt.Errorf("%s %s: %w", what, hash, err)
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
// deleteFiles, in the background.
func (e *Engine) Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error {
	ent, err := e.begin(ctx, hash)
	if err != nil {
		return err
	}
	defer ent.op.Unlock()
	_, found, err := e.report(ctx, ent)
	if err != nil {
		return callError("remove", hash, err)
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
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return engine.ErrClosed
	}
	if err := e.client.SetDownloadLimit(ctx, limits.Download); err != nil {
		return fmt.Errorf("set the download rate limit: %w", err)
	}
	if err := e.client.SetUploadLimit(ctx, limits.Upload); err != nil {
		return fmt.Errorf("set the upload rate limit: %w", err)
	}
	return nil
}

// watchMetadata looks, every interval, whether a magnet link with work left
// from Add has its metadata, and does that work. It asks qBittorrent only
// while there is such a torrent, and returns when ctx is cancelled.
func (e *Engine) watchMetadata(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var waiting []*entry
		var ids []engine.InfoHash
		e.mu.Lock()
		for _, ent := range e.order {
			if ent.pending != nil {
				waiting = append(waiting, ent)
				ids = append(ids, ent.id)
			}
		}
		e.mu.Unlock()
		if len(waiting) == 0 {
			continue
		}
		reports, err := e.reports(ctx, waiting, qbt.InfoFilter{Hashes: ids})
		if err != nil {
			e.logger.Debug("cannot ask qbittorrent for the metadata of magnet links", "err", err)
			continue
		}
		for _, ent := range waiting {
			if t, ok := reports[ent]; ok && hasMetadata(t) {
				e.finishPending(ctx, ent)
			}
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
