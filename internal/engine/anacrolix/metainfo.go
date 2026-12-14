package anacrolix

import (
	"context"
	"fmt"

	"github.com/anacrolix/torrent/bencode"

	"github.com/tamas-labs/vela/internal/engine"
)

// MetaInfo returns the torrent's metainfo as a .torrent file: the info
// dictionary and the trackers the client knows. It returns nil while a magnet
// link waits for its metadata.
func (e *Engine) MetaInfo(ctx context.Context, hash engine.InfoHash) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	ent, err := e.lookupLocked(hash)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if ent.t.Info() == nil {
		return nil, nil
	}
	data, err := bencode.Marshal(ent.t.Metainfo())
	if err != nil {
		return nil, fmt.Errorf("metainfo of %s: %w", hash, err)
	}
	return data, nil
}
