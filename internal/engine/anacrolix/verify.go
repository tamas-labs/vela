package anacrolix

import (
	"context"

	"github.com/tamas-labs/vela/internal/engine"
)

// Verify clears the error of the torrent and hashes every piece on the disk
// again, in the background. A piece that fails, e.g. because its file is
// gone, is marked incomplete in the storage and the piece completion
// database, and the client downloads it again unless the torrent is paused.
// Until the check ends, the torrent is reported in StateDownloading, not
// StateSeeding: anacrolix reports it complete between two pieces. Closing
// the torrent, by Remove or Close, ends the check.
func (e *Engine) Verify(ctx context.Context, hash engine.InfoHash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ent, err := e.lookupLocked(hash)
	if err != nil {
		return err
	}
	if ent.err != "" {
		// As in Resume, but the pause stays: a paused torrent downloads only
		// after Resume.
		e.clearErrorLocked(ent)
		if !ent.paused {
			ent.t.AllowDataDownload()
		}
	}
	select {
	case <-ent.t.GotInfo():
	default:
		// No metadata, no pieces to check. A completed torrent's files are
		// checked when it arrives (see downloadWhenReady).
		e.logger.Info("torrent error cleared; no metadata to check yet", "hash", hash)
		return nil
	}
	if ent.verifying {
		ent.verifyAgain = true
		return nil
	}
	ent.verifying = true
	// Close sets e.closed under e.mu before it waits for e.wg, so this Go
	// cannot come after the Wait.
	e.wg.Go(func() { e.verify(ent) })
	e.logger.Info("checking the torrent's data", "hash", hash)
	return nil
}

// verify hashes every piece of ent, again if Verify was called meanwhile. It
// returns when the check is done or the torrent is closed.
func (e *Engine) verify(ent *entry) {
	for {
		// The check ends when the torrent closes, so it needs no context of
		// its own.
		err := ent.t.VerifyDataContext(context.Background())
		e.mu.Lock()
		again := ent.verifyAgain && err == nil
		ent.verifyAgain = false
		ent.verifying = again
		e.mu.Unlock()
		switch {
		case err == nil:
			e.logger.Info("torrent data checked", "hash", ent.hash, "bytes_completed", ent.t.BytesCompleted(), "again", again)
		case isClosed(ent):
			e.logger.Info("torrent data check stopped: the torrent is closed", "hash", ent.hash)
		default:
			e.logger.Warn("torrent data check", "hash", ent.hash, "err", err)
		}
		if !again {
			return
		}
	}
}

// isClosed reports whether the torrent of ent was closed, by Remove or by
// the client's Close.
func isClosed(ent *entry) bool {
	select {
	case <-ent.t.Closed():
		return true
	default:
		return false
	}
}
