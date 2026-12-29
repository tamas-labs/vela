package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// DownloadRoot is what the endpoints of the download root need of the
// service; *service.Service implements it.
type DownloadRoot interface {
	// ListFolders returns the folders in dir, relative to the download root,
	// sorted by name. A dir that does not exist is an error matching
	// fs.ErrNotExist.
	ListFolders(ctx context.Context, dir string) ([]service.Folder, error)
	// Space returns the space on the volume of the download root, or an error
	// matching errors.ErrUnsupported where the daemon cannot tell.
	Space(ctx context.Context) (service.Space, error)
}

var _ DownloadRoot = (*service.Service)(nil)

// errFolderNotFound means the folder asked for does not exist; it is
// answered with 404.
var errFolderNotFound = errors.New("folder not found")

// ListFolders lists the subfolders of a folder under the download root.
func (s *Server) ListFolders(ctx context.Context, req gen.ListFoldersRequestObject) (gen.ListFoldersResponseObject, error) {
	var dir string
	if req.Params.Path != nil {
		dir = *req.Params.Path
	}
	folders, err := s.root.ListFolders(ctx, dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w", errFolderNotFound, err)
	}
	if err != nil {
		return nil, err
	}
	// Not nil, so that no folders is [], not null.
	list := make(gen.ListFolders200JSONResponse, len(folders))
	for i, f := range folders {
		list[i] = gen.Folder{Name: f.Name, Path: f.Path, HasChildren: f.HasChildren}
	}
	return list, nil
}

// GetStats returns the totals of the daemon. The rates and the counts come
// from the torrent list, as ListTorrents reports it, so the two agree. The
// space is null where the daemon cannot tell. altSpeedActive and
// lowDiskSpaceActive come from the settings.
func (s *Server) GetStats(ctx context.Context, _ gen.GetStatsRequestObject) (gen.GetStatsResponseObject, error) {
	ts, err := s.torrents.List(ctx)
	if err != nil {
		return nil, err
	}
	stats := gen.Stats{Version: s.version, UptimeSeconds: s.uptime(), Engine: engineDTO(s.engine.EngineInfo())}
	for _, t := range ts {
		dto := torrentDTO(t)
		stats.DownRate += dto.DownRate
		stats.UpRate += dto.UpRate
		if err := count(&stats.Torrents, dto.State); err != nil {
			return nil, err
		}
	}
	if stats.AltSpeedActive, err = s.settings.AltSpeedActive(ctx); err != nil {
		return nil, err
	}
	if stats.LowDiskSpaceActive, err = s.settings.LowDiskSpaceActive(ctx); err != nil {
		return nil, err
	}
	sp, err := s.root.Space(ctx)
	switch {
	case errors.Is(err, errors.ErrUnsupported):
	case err != nil:
		return nil, err
	default:
		stats.FreeBytes, stats.TotalBytes = &sp.Free, &sp.Total
	}
	return gen.GetStats200JSONResponse(stats), nil
}

// engineDTO converts the description of the torrent client.
func engineDTO(info engine.Info) gen.EngineInfo {
	dto := gen.EngineInfo{Name: info.Name, Version: info.Version}
	if info.Warning != "" {
		dto.Warning = &info.Warning
	}
	return dto
}

// count adds a torrent in state to c.
func count(c *gen.StateCounts, state gen.TorrentState) error {
	switch state {
	case gen.TorrentStateMetadata:
		c.Metadata++
	case gen.TorrentStateQueued:
		c.Queued++
	case gen.TorrentStateDownloading:
		c.Downloading++
	case gen.TorrentStateSeeding:
		c.Seeding++
	case gen.TorrentStatePaused:
		c.Paused++
	case gen.TorrentStateError:
		c.Error++
	default:
		// A state the spec does not know is a bug of the daemon.
		return fmt.Errorf("count the torrents: unknown state %q", state)
	}
	return nil
}
