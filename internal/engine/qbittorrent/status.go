package qbittorrent

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

// Get returns the status of one torrent, from the snapshot.
func (e *Engine) Get(ctx context.Context, hash engine.InfoHash) (engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return engine.Status{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ent, err := e.lookupLocked(hash)
	if err != nil {
		return engine.Status{}, err
	}
	return e.statusLocked(ent), nil
}

// List returns the status of every torrent, oldest first, from the snapshot.
func (e *Engine) List(ctx context.Context) ([]engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, engine.ErrClosed
	}
	list := make([]engine.Status, len(e.order))
	for i, ent := range e.order {
		list[i] = e.statusLocked(ent)
	}
	return list, nil
}

// statusLocked returns the status of ent from its last report.
func (e *Engine) statusLocked(ent *entry) engine.Status {
	return ent.status(ent.report, e.snapshot.at, e.settle)
}

// phase is a state of qBittorrent, as far as the engine needs it.
type phase int

const (
	phaseDownloading phase = iota
	phaseSeeding
	phaseChecking
	phaseStopped
	phaseError
	phaseFilesMissing
)

// phases are the states of qBittorrent 5.x. One that is not here counts as
// downloading; hasMetadata and the sizes tell the rest.
var phases = map[string]phase{
	"metaDL":             phaseDownloading,
	"forcedMetaDL":       phaseDownloading,
	"downloading":        phaseDownloading,
	"forcedDL":           phaseDownloading,
	"stalledDL":          phaseDownloading,
	"queuedDL":           phaseDownloading,
	"allocating":         phaseDownloading,
	"uploading":          phaseSeeding,
	"forcedUP":           phaseSeeding,
	"stalledUP":          phaseSeeding,
	"queuedUP":           phaseSeeding,
	"moving":             phaseSeeding, // if every file is complete, see status
	"checkingDL":         phaseChecking,
	"checkingUP":         phaseChecking,
	"checkingResumeData": phaseChecking,
	"stoppedDL":          phaseStopped,
	"stoppedUP":          phaseStopped,
	"error":              phaseError,
	"unknown":            phaseError,
	"missingFiles":       phaseFilesMissing,
}

// hasMetadata tells whether qBittorrent has the metadata of a torrent.
// Without it the total size is -1.
func hasMetadata(t qbt.Torrent) bool { return t.TotalSize >= 0 }

// metadataName returns the name the metadata gives a torrent added from a
// magnet link; t.Name stays that of the link. With the content layout Add
// asks for, the content is SavePath/name, or SavePath/name/file.
func metadataName(t qbt.Torrent) string {
	rel, err := filepath.Rel(t.SavePath, t.ContentPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return t.Name
	}
	name, _, _ := strings.Cut(rel, "/")
	return name
}

// status combines what qBittorrent reported of the torrent at the time at, nil
// if it does not have it, with what the engine was asked for. The caller
// holds Engine.mu.
//
// Until settle after a command the report may be from before it. The engine
// then trusts its own memory: a torrent it has just started is not paused,
// nor in error, whatever the report says. What counts is the time of the
// report, not the present: while qBittorrent is down no newer one comes.
func (ent *entry) status(t *qbt.Torrent, at time.Time, settle time.Duration) engine.Status {
	st := engine.Status{
		InfoHash: ent.hash,
		Name:     ent.name,
		SavePath: ent.savePath,
		AddedAt:  ent.addedAt,

		BytesUploaded: ent.uploaded,
	}
	fail := func(msg string) engine.Status {
		st.State, st.Error = engine.StateError, msg
		st.DownloadRate, st.UploadRate = 0, 0
		return st
	}
	if t == nil {
		return fail(errGone.Error())
	}

	recent := func(cmd time.Time) bool { return !cmd.IsZero() && at.Sub(cmd) < settle }
	known := hasMetadata(*t)
	if known {
		if ent.magnet {
			st.Name = metadataName(*t)
		}
		st.Size, st.BytesCompleted = t.Size, t.Completed
		if sel := ent.selection; recent(sel.at) && (!sel.added || sel.size != t.Size) {
			st.Size, st.BytesCompleted = sel.size, sel.completed
		}
		// After files were skipped, the report can count what is
		// downloaded of them for a moment.
		st.BytesCompleted = min(st.BytesCompleted, st.Size)
		if st.Size > 0 {
			st.Progress = float64(st.BytesCompleted) / float64(st.Size)
		}
	}
	st.DownloadRate, st.UploadRate = t.DLSpeed, t.UPSpeed
	st.Peers = t.NumSeeds + t.NumLeechs

	ph := phases[t.State]
	settled := !recent(ent.changed)
	switch {
	case ent.err != "":
		return fail(ent.err)
	case ph == phaseFilesMissing && settled:
		return fail(engine.ErrFilesMissing.Error())
	case ph == phaseError && settled:
		return fail("qbittorrent stopped the torrent with an error, e.g. a failed write; its log has the reason")
	case ent.paused, ph == phaseStopped && settled && ent.pending == nil:
		// The second is a torrent stopped in the WebUI. One with pending
		// work is stopped by its stop condition, and goes on by itself.
		st.State = engine.StatePaused
		st.DownloadRate, st.UploadRate = 0, 0
	case !known:
		st.State = engine.StateMetadata
	case st.BytesCompleted >= st.Size && (ph == phaseSeeding || ph == phaseStopped) && !recent(ent.checked):
		st.State = engine.StateSeeding
	default:
		st.State = engine.StateDownloading
	}
	if st.State != engine.StatePaused {
		st.TrackerMessage = ent.trackerMessage
	}
	return st
}
