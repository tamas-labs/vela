package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// qBittorrent keeps its torrents itself, so after a restart of vela it still
// has them. Add takes such a torrent over, by its tag, in place of adding it;
// Restored stops those with the tag that vela does not know any more.

var _ engine.Reconciler = (*Engine)(nil)

// kept returns the torrent of ent if qBittorrent has it with the tag of the
// engine. The snapshot tells whether to ask: it has every torrent with the
// tag. It can be older than a removal, so what counts is the answer.
func (e *Engine) kept(ctx context.Context, ent *entry) (qbt.Torrent, bool, error) {
	id := ent.hash
	e.mu.Lock()
	t := e.snapshot.find(ent)
	if t != nil {
		if parsed, err := engine.ParseInfoHash(t.Hash); err == nil {
			id = parsed
		}
	}
	e.mu.Unlock()
	if t == nil {
		return qbt.Torrent{}, false, nil
	}
	now, found, err := e.find(ctx, id, ent.hash)
	if err != nil {
		return qbt.Torrent{}, false, fmt.Errorf("look for torrent %s: %w", ent.hash, err)
	}
	return now, found && now.HasTag(e.tag), nil
}

// adopt takes over t, a torrent that qBittorrent kept: it gets the pause and
// the file selection of req. If qBittorrent saves it in another directory, it
// is stopped with an error, as vela does not move data. If adopt fails, the
// torrent stays in qBittorrent.
//
// With req.Completed the files are looked for as for a torrent that is
// added: to start one whose files are gone, e.g. as the volume is not
// mounted, has qBittorrent download them again.
func (e *Engine) adopt(ctx context.Context, ent *entry, req engine.AddRequest, t qbt.Torrent) error {
	id, err := engine.ParseInfoHash(t.Hash)
	if err != nil {
		return fmt.Errorf("take over torrent %s: the ID qbittorrent gave: %w", ent.hash, err)
	}
	misplaced := ent.placeError(t)
	e.update(ent, func(s *entryState) {
		s.id, s.idFinal = id, hasMetadata(t)
		s.adopted = true
		s.pending = nil
		// The count goes on: the first status must have what it is now.
		s.countUpload(&t)
		if misplaced != nil {
			s.misplaced, s.err = true, misplaced.Error()
		}
	})
	if misplaced != nil {
		e.logger.Error("torrent stopped", "hash", ent.hash, "err", misplaced)
	}
	if err := e.adoptState(ctx, ent, req, t, misplaced != nil); err != nil {
		return fmt.Errorf("take over torrent %s: %w", ent.hash, err)
	}
	return nil
}

// adoptState stops or starts t, a torrent taken over, and selects its files.
func (e *Engine) adoptState(ctx context.Context, ent *entry, req engine.AddRequest, t qbt.Torrent, misplaced bool) error {
	id := e.state(ent).id
	if req.Paused || misplaced {
		if err := e.client.Stop(ctx, id); err != nil || misplaced {
			return err
		}
	}
	ph := phases[t.State]
	w := &pendingWork{
		skip:      slices.Clone(req.SkipFiles),
		completed: req.Completed,
		checked:   ph == phaseChecking || (t.Size > 0 && t.Completed >= t.Size),
	}
	if hasMetadata(t) {
		return e.prepare(ctx, ent, w)
	}
	pending := len(w.skip) > 0 || w.completed
	if pending {
		e.update(ent, func(s *entryState) { s.pending = w })
	}
	if req.Paused || (pending && ph != phaseStopped) {
		// Starting it would lift the stop condition Add gave it.
		return nil
	}
	return e.client.Start(ctx, id)
}

// placeError returns an error if t is saved in another directory than vela has
// it. The paths are compared as they are written: a symbolic link is not
// followed.
func (ent *entry) placeError(t qbt.Torrent) error {
	if path := filepath.Clean(t.SavePath); path != ent.savePath {
		return fmt.Errorf("qbittorrent saves the torrent in %s, but vela in %s; vela does not move data: set the location back in qbittorrent, then resume the torrent", path, ent.savePath)
	}
	return nil
}

// stillMisplaced looks again whether t, a torrent stopped as it is misplaced,
// still is, and returns that error. If not, the torrent is like any other
// from then on. The caller holds ent.op.
func (e *Engine) stillMisplaced(ent *entry, t qbt.Torrent) error {
	if !e.state(ent).misplaced {
		return nil
	}
	err := ent.placeError(t)
	e.update(ent, func(s *entryState) {
		if err == nil {
			s.misplaced = false
			return
		}
		s.err = err.Error()
	})
	return err
}

// Restored stops the torrents that have the tag of the engine but were not
// added to it: vela does not know them any more, so nothing would limit their
// seeding. They stay in qBittorrent, with their files.
func (e *Engine) Restored(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.reachable(); err != nil {
		return err
	}
	list, err := e.client.Torrents(ctx, qbt.InfoFilter{Tag: e.tag})
	if err != nil {
		return fmt.Errorf("list the torrents of qbittorrent: %w", engineError(err))
	}
	var stop []engine.InfoHash
	for _, t := range list {
		if e.knows(t) {
			continue
		}
		id, err := engine.ParseInfoHash(t.Hash)
		if err != nil {
			return fmt.Errorf("the ID of a torrent of qbittorrent: %w", err)
		}
		stop = append(stop, id)
		e.logger.Warn("a torrent in qbittorrent has the tag of vela, but vela does not have it: it is stopped, and its files stay",
			"hash", id, "name", t.Name, "save_path", t.SavePath)
	}
	if len(stop) > 0 {
		if err := e.client.Stop(ctx, stop...); err != nil {
			return fmt.Errorf("stop the torrents vela does not have: %w", engineError(err))
		}
	}

	kept, added, misplaced := 0, 0, 0
	e.mu.Lock()
	for _, ent := range e.order {
		switch {
		case ent.misplaced:
			misplaced++
		case ent.adopted:
			kept++
		default:
			added++
		}
	}
	foreign := e.foreign
	e.mu.Unlock()
	e.logger.Info("torrents reconciled", "kept", kept, "added", added, "misplaced", misplaced,
		"stopped", len(stop), "without_tag", foreign)
	return nil
}

// knows reports whether t is a torrent of the engine.
func (e *Engine) knows(t qbt.Torrent) bool {
	hash, err := engine.ParseInfoHash(t.InfohashV1)
	if err != nil {
		return false // only a v2 hash: vela adds no such torrent
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.torrents[hash] != nil
}

// noteForeign counts the torrents Add refused because qBittorrent has them
// without the tag of the engine, for the log of Restored.
func (e *Engine) noteForeign(err error) {
	if !errors.Is(err, engine.ErrAlreadyExists) {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.foreign++
}

// resumeMisplaced is Resume for a torrent stopped as it is misplaced. It
// reports whether the torrent can start: the location was set back.
// Otherwise it goes on in its error, as one whose error comes back at once.
func (e *Engine) resumeMisplaced(ctx context.Context, ent *entry) (bool, error) {
	t, found, err := e.report(ctx, ent)
	switch {
	case err != nil:
		return false, err
	case !found:
		return false, errGone
	}
	if err := e.stillMisplaced(ent, t); err != nil {
		now := time.Now()
		e.update(ent, func(s *entryState) { s.paused, s.changed = false, now })
		e.logger.Warn("the torrent is not resumed", "hash", ent.hash, "err", err)
		return false, nil
	}
	return true, nil
}
