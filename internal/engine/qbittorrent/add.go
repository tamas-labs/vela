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
	"github.com/tamas-labs/vela/internal/engine/torrentmeta"
)

// Add adds a torrent from a magnet link or .torrent file. The info hash is
// computed here, so a torrent the engine already has is refused without
// asking qBittorrent; one that qBittorrent has from someone else is refused
// too, with the same error. One it kept from an earlier run of vela is taken
// over (see reconcile.go).
//
// A torrent with files to skip, or with files to look for (req.Completed),
// must not download anything before that is done: a .torrent file is added
// stopped and then started, and a magnet link gets a stop condition, for
// watchMetadata to go on once the metadata is there.
func (e *Engine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return engine.Status{}, err
	}
	if err := req.Validate(); err != nil {
		return engine.Status{}, err
	}
	ent, report, err := parse(req)
	if err != nil {
		return engine.Status{}, err
	}
	if err := e.reserve(ent); err != nil {
		return engine.Status{}, err
	}
	if err := e.reachable(); err != nil {
		e.forget(ent)
		return engine.Status{}, err
	}
	// Until the end no other method finds the torrent.
	t, kept, err := e.kept(ctx, ent)
	switch {
	case err != nil:
	case kept:
		report = t
		err = e.adopt(ctx, ent, req, t)
	default:
		err = e.add(ctx, ent, req)
		e.noteForeign(err)
	}
	if err != nil {
		e.forget(ent)
		return engine.Status{}, engineError(err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	ent.ready = true
	ent.changed = time.Now()
	ent.report = &report // until the snapshot has the torrent
	e.order = append(e.order, ent)
	msg := "torrent added"
	if kept {
		msg = "torrent taken over from qbittorrent"
	}
	e.logger.Info(msg, "hash", ent.hash, "name", ent.name, "save_path", ent.savePath)
	return e.statusLocked(ent), nil
}

// parse reads the torrent of req. It returns its entry, and a report as
// qBittorrent gives it of a torrent just added.
func parse(req engine.AddRequest) (*entry, qbt.Torrent, error) {
	ent := &entry{savePath: filepath.Clean(req.SavePath), addedAt: req.AddedAt}
	ent.paused = req.Paused
	if ent.addedAt.IsZero() {
		ent.addedAt = time.Now()
	}
	prepare := len(req.SkipFiles) > 0 || req.Completed

	if req.Magnet != "" {
		hash, name, err := torrentmeta.ParseMagnet(req.Magnet)
		if err != nil {
			return nil, qbt.Torrent{}, err
		}
		ent.hash, ent.name, ent.magnet = hash, name, true
		if prepare {
			ent.pending = &pendingWork{skip: slices.Clone(req.SkipFiles), completed: req.Completed}
		}
		return ent, qbt.Torrent{State: "metaDL", TotalSize: -1}, nil
	}

	mi, err := torrentmeta.Parse(req.Torrent)
	if err != nil {
		return nil, qbt.Torrent{}, err
	}
	ent.hash, ent.name = mi.InfoHash, mi.Name
	var sizes []int64
	for _, f := range mi.Files {
		if !f.Padding {
			sizes = append(sizes, f.Length)
		}
	}
	marks, err := skipMarks(len(sizes), req.SkipFiles)
	if err != nil {
		return nil, qbt.Torrent{}, err
	}
	report := qbt.Torrent{State: "checkingResumeData", TotalSize: mi.Size}
	for i, size := range sizes {
		if !marks[i] {
			report.Size += size
		}
	}
	return ent, report, nil
}

// reserve registers ent, so that another Add of the same torrent is refused.
func (e *Engine) reserve(ent *entry) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return engine.ErrClosed
	}
	if _, ok := e.torrents[ent.hash]; ok {
		return fmt.Errorf("%w: %s", engine.ErrAlreadyExists, ent.hash)
	}
	e.torrents[ent.hash] = ent
	return nil
}

// add adds the torrent to qBittorrent and prepares it. If it fails, the
// torrent is not left there.
func (e *Engine) add(ctx context.Context, ent *entry, req engine.AddRequest) error {
	prepare := len(req.SkipFiles) > 0 || req.Completed
	opts := qbt.AddOptions{
		Magnet:        req.Magnet,
		Torrent:       req.Torrent,
		SavePath:      ent.savePath,
		Stopped:       req.Paused || (prepare && req.Magnet == ""),
		Tags:          []string{e.tag},
		ContentLayout: "Original", // engine.File.Path follows it
		// Not the one of the preferences, which would stop every magnet link.
		StopCondition: qbt.StopNever,
	}
	if ent.pending != nil && !req.Paused {
		opts.StopCondition = qbt.StopAfterMetadata
	}

	started := time.Now()
	if err := e.client.Add(ctx, opts); err != nil {
		return e.addFailed(ctx, ent, started, err)
	}
	t, err := e.waitAdded(ctx, ent.hash)
	if err != nil {
		e.undoAdd(ctx, ent.hash)
		return fmt.Errorf("add torrent %s: %w", ent.hash, err)
	}
	id, err := engine.ParseInfoHash(t.Hash)
	if err != nil {
		e.undoAdd(ctx, ent.hash)
		return fmt.Errorf("add torrent %s: the ID qbittorrent gave: %w", ent.hash, err)
	}
	e.update(ent, func(s *entryState) { s.id, s.idFinal = id, !ent.magnet || hasMetadata(t) })
	if prepare && req.Magnet == "" {
		if err := e.prepare(ctx, ent, &pendingWork{skip: req.SkipFiles, completed: req.Completed}); err != nil {
			e.undoAdd(ctx, id)
			return fmt.Errorf("add torrent %s: %w", ent.hash, err)
		}
	}
	return nil
}

// addFailed turns the error of torrents/add into one of the engine.
func (e *Engine) addFailed(ctx context.Context, ent *entry, started time.Time, err error) error {
	wrapped := fmt.Errorf("add torrent %s: %w", ent.hash, err)
	if errors.Is(err, qbt.ErrInvalidTorrent) {
		return fmt.Errorf("%w: %w", engine.ErrInvalidInput, wrapped)
	}
	var refused *qbt.StatusError
	if errors.As(err, &refused) && !errors.Is(err, qbt.ErrNotAdded) {
		return wrapped
	}

	// Refused without a reason, or no answer came, e.g. as the caller gave
	// up. Whether the torrent is there tells which.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	t, found, ferr := e.find(ctx, ent.hash, ent.hash)
	switch {
	case ferr != nil || !found:
		return wrapped
	case errors.Is(err, qbt.ErrNotAdded):
		return fmt.Errorf("%w: %s is in qbittorrent, but this engine did not add it", engine.ErrAlreadyExists, ent.hash)
	case t.HasTag(e.tag) && t.AddedOn >= started.Unix():
		// It was added by the call that got no answer.
		if id, perr := engine.ParseInfoHash(t.Hash); perr == nil {
			e.undoAdd(ctx, id)
		}
	}
	return wrapped
}

// waitAdded waits until the torrent is in qBittorrent, which adds it in the
// background.
func (e *Engine) waitAdded(ctx context.Context, hash engine.InfoHash) (qbt.Torrent, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, addTimeout, errors.New("qbittorrent took the torrent, but does not list it"))
	defer cancel()
	for {
		t, found, err := e.find(ctx, hash, hash)
		if err == nil && found {
			return t, nil
		}
		if err != nil && ctx.Err() == nil {
			return qbt.Torrent{}, err
		}
		select {
		case <-ctx.Done():
			return qbt.Torrent{}, context.Cause(ctx)
		case <-time.After(addPollInterval):
		}
	}
}

// undoAdd takes a torrent that was just added out of qBittorrent again; its
// files stay. The context of the caller may be over already.
func (e *Engine) undoAdd(ctx context.Context, id engine.InfoHash) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := e.client.Delete(ctx, false, id); err != nil {
		e.logger.Warn("a torrent whose adding failed stays in qbittorrent", "hash", id, "err", err)
	}
}

// prepare does the work of w, now that qBittorrent knows the files of the
// torrent: it skips the files of w.skip and, with w.completed, looks for the
// others on the disk. If one is missing, the torrent stays stopped with an
// error. Otherwise it is started, unless it is paused. The caller holds
// ent.op, or is Add.
func (e *Engine) prepare(ctx context.Context, ent *entry, w *pendingWork) error {
	id := e.state(ent).id
	files, err := e.client.Files(ctx, id)
	if err != nil {
		return err
	}
	// The indexes of a .torrent file were checked before.
	marks := pendingMarks(len(files), w.skip)
	if err := e.setPriorities(ctx, id, files, marks); err != nil {
		return err
	}
	var missing error
	if w.completed {
		missing = missingFiles(ent.savePath, files, marks)
	}
	paused := e.state(ent).paused
	switch {
	case missing != nil:
		// A magnet link that was paused and resumed has no stop condition.
		err = e.client.Stop(ctx, id)
	case !paused:
		err = e.client.Start(ctx, id)
	case w.completed && !w.checked:
		// A torrent added stopped is not checked, so it would be reported
		// with nothing downloaded until it is started.
		err = e.client.Recheck(ctx, id)
	}
	if err != nil {
		return err
	}
	now := time.Now()
	e.update(ent, func(s *entryState) {
		s.pending = nil
		s.changed = now
		s.selection = selectionOf(files, marks, now)
		s.selection.added = true
		if missing != nil {
			s.err = missing.Error()
		}
	})
	if missing != nil {
		e.logger.Error("torrent stopped", "hash", ent.hash, "err", missing)
	}
	return nil
}
