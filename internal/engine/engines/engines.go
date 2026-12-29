// Package engines creates the torrent engine that the configuration selects,
// for the daemon and vela-dev alike.
package engines

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/anacrolix"
	"github.com/tamas-labs/vela/internal/engine/qbittorrent"
)

// Options are what New needs besides the configuration.
type Options struct {
	// Tag marks the torrents in qBittorrent as those of this program; empty
	// means the tag of the daemon. The other engine ignores it.
	Tag string
	// Logger receives the engine's events; nil discards them.
	Logger *slog.Logger
}

// New starts the engine that cfg.Engine names. It expects a validated
// configuration.
func New(ctx context.Context, cfg config.Config, opts Options) (engine.Engine, error) {
	// Each case returns the error alone: a nil *Engine in the interface
	// would not be nil.
	switch cfg.Engine {
	case config.EngineQBittorrent:
		eng, err := qbittorrent.New(ctx, qbittorrentOptions(cfg, opts))
		if err != nil {
			return nil, err
		}
		return eng, nil
	case config.EngineAnacrolix:
		eng, err := anacrolix.New(ctx, anacrolixOptions(cfg, opts))
		if err != nil {
			return nil, err
		}
		return eng, nil
	default:
		return nil, fmt.Errorf("unknown engine %q", cfg.Engine)
	}
}

func qbittorrentOptions(cfg config.Config, opts Options) qbittorrent.Options {
	return qbittorrent.Options{
		URL:      cfg.QBittorrent.URL,
		Username: cfg.QBittorrent.Username,
		Password: cfg.QBittorrent.Password,
		Tag:      opts.Tag,
		Preferences: qbittorrent.PreferenceSettings{
			PeerPort:           cfg.PeerPort,
			MaxConnsPerTorrent: cfg.MaxConnsPerTorrent,
			DHT:                cfg.DHT,
			DownloadDir:        cfg.DownloadDir,
		},
		Logger: opts.Logger,
	}
}

func anacrolixOptions(cfg config.Config, opts Options) anacrolix.Options {
	return anacrolix.Options{
		DataDir:            cfg.DataDir,
		DownloadDir:        cfg.DownloadDir,
		PeerPort:           cfg.PeerPort,
		MaxConnsPerTorrent: cfg.MaxConnsPerTorrent,
		DHT:                cfg.DHT,
		Logger:             opts.Logger,
	}
}
