package api

import (
	"context"
	"fmt"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// Torrents is what the endpoints of the torrents need of the service;
// *service.Service implements it.
type Torrents interface {
	// List returns every torrent in the order of the queue.
	List(ctx context.Context) ([]service.Torrent, error)
	// Get returns one torrent, or an error matching engine.ErrNotFound.
	Get(ctx context.Context, hash engine.InfoHash) (service.Torrent, error)
	// Files returns the files of a torrent, or an error matching
	// engine.ErrNotFound.
	Files(ctx context.Context, hash engine.InfoHash) ([]engine.File, error)
	// Add adds a torrent that saves its files under dir, relative to the
	// download root; with paused it is added paused by the user.
	Add(ctx context.Context, src service.Source, dir string, paused bool) (service.Torrent, error)
	// Move puts a torrent at place pos of the queue, from 1.
	Move(ctx context.Context, hash engine.InfoHash, pos int64) error
	// SetFileSelection downloads the files of a torrent at the indexes of
	// selected, in the order of Files, and skips the others.
	SetFileSelection(ctx context.Context, hash engine.InfoHash, selected []int) error
	// Pause pauses a torrent.
	Pause(ctx context.Context, hash engine.InfoHash) error
	// Resume resumes a torrent.
	Resume(ctx context.Context, hash engine.InfoHash) error
	// Redownload checks the data of a torrent again and downloads what is
	// missing.
	Redownload(ctx context.Context, hash engine.InfoHash) error
	// Remove removes a torrent, with its files if deleteFiles is set.
	Remove(ctx context.Context, hash engine.InfoHash, deleteFiles bool) error
}

var _ Torrents = (*service.Service)(nil)

// ListTorrents lists the torrents in the order of the queue, those in the
// state asked for only.
func (s *Server) ListTorrents(ctx context.Context, req gen.ListTorrentsRequestObject) (gen.ListTorrentsResponseObject, error) {
	var state gen.TorrentState
	if req.Params.State != nil {
		// The generated code takes any string for the enum.
		state = *req.Params.State
		if !state.Valid() {
			return nil, fmt.Errorf("%w: unknown state %q", engine.ErrInvalidInput, state)
		}
	}
	ts, err := s.torrents.List(ctx)
	if err != nil {
		return nil, err
	}
	list := make(gen.ListTorrents200JSONResponse, 0, len(ts))
	for _, t := range ts {
		dto := torrentDTO(t)
		if state == "" || dto.State == state {
			list = append(list, dto)
		}
	}
	return list, nil
}

// GetTorrent returns a torrent.
func (s *Server) GetTorrent(ctx context.Context, req gen.GetTorrentRequestObject) (gen.GetTorrentResponseObject, error) {
	hash, err := engine.ParseInfoHash(req.Id)
	if err != nil {
		return nil, err
	}
	t, err := s.torrents.Get(ctx, hash)
	if err != nil {
		return nil, err
	}
	return gen.GetTorrent200JSONResponse(torrentDTO(t)), nil
}

// ListTorrentFiles lists the files of a torrent.
func (s *Server) ListTorrentFiles(ctx context.Context, req gen.ListTorrentFilesRequestObject) (gen.ListTorrentFilesResponseObject, error) {
	hash, err := engine.ParseInfoHash(req.Id)
	if err != nil {
		return nil, err
	}
	list, err := s.files(ctx, hash)
	if err != nil {
		return nil, err
	}
	return gen.ListTorrentFiles200JSONResponse(list), nil
}

// files returns the files of a torrent as the API reports them.
func (s *Server) files(ctx context.Context, hash engine.InfoHash) ([]gen.TorrentFile, error) {
	files, err := s.torrents.Files(ctx, hash)
	if err != nil {
		return nil, err
	}
	// Not nil, so that no files is [], not null.
	list := make([]gen.TorrentFile, len(files))
	for i, f := range files {
		list[i] = fileDTO(i, f)
	}
	return list, nil
}

// torrentDTO is the answer for a torrent: the only place that maps the
// service's torrent to the API's. The times are in UTC; completedAt, error
// and trackerMessage are null when there is none.
func torrentDTO(t service.Torrent) gen.Torrent {
	dto := gen.Torrent{
		Id:            t.InfoHash.String(),
		Name:          t.Name,
		State:         gen.TorrentState(t.State),
		Path:          t.Dir,
		SizeBytes:     t.Size,
		DoneBytes:     t.BytesCompleted,
		Progress:      t.Progress,
		DownRate:      t.DownloadRate,
		UpRate:        t.UploadRate,
		Peers:         t.Peers,
		QueuePosition: int(t.QueuePos),
		Paused:        t.Paused,
		UploadedBytes: t.UploadedBytes,
		AddedAt:       t.AddedAt.UTC(),
	}
	if t.PauseReason != "" {
		reason := gen.PauseReason(t.PauseReason)
		dto.PauseReason = &reason
	}
	if !t.CompletedAt.IsZero() {
		at := t.CompletedAt.UTC()
		dto.CompletedAt = &at
	}
	// The error says why a torrent is in the error state. A queued torrent
	// may still carry the error it was resumed from.
	if t.State == engine.StateError && t.Error != "" {
		msg := t.Error
		dto.Error = &msg
	}
	if t.TrackerMessage != "" {
		msg := t.TrackerMessage
		dto.TrackerMessage = &msg
	}
	return dto
}

// fileDTO is the answer for the file at index i of a torrent; an empty file
// counts as complete.
func fileDTO(i int, f engine.File) gen.TorrentFile {
	progress := 1.0
	if f.Size > 0 {
		progress = float64(f.BytesCompleted) / float64(f.Size)
	}
	return gen.TorrentFile{
		Index:     i,
		Path:      f.Path,
		SizeBytes: f.Size,
		DoneBytes: f.BytesCompleted,
		Progress:  progress,
		Selected:  f.Selected,
	}
}
