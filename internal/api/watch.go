package api

import (
	"context"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/watch"
)

// Watch is what the watch folder endpoints need of the watch folder.
type Watch interface {
	// Rescan asks for a look through the whole download root, which runs in
	// the background. It returns watch.ErrDisabled if the watch folder is
	// off.
	Rescan(ctx context.Context) error
	// Events returns the last files processed, the newest first.
	Events(ctx context.Context) ([]watch.Event, error)
}

var _ Watch = (*watch.Watcher)(nil)

// RescanWatchFolder starts a rescan of the watch folder and answers at
// once.
func (s *Server) RescanWatchFolder(ctx context.Context, _ gen.RescanWatchFolderRequestObject) (gen.RescanWatchFolderResponseObject, error) {
	if err := s.watch.Rescan(ctx); err != nil {
		return nil, err
	}
	return gen.RescanWatchFolder202Response{}, nil
}

// ListWatchEvents answers with the last files the watch folder processed.
func (s *Server) ListWatchEvents(ctx context.Context, _ gen.ListWatchEventsRequestObject) (gen.ListWatchEventsResponseObject, error) {
	evs, err := s.watch.Events(ctx)
	if err != nil {
		return nil, err
	}
	out := make(gen.ListWatchEvents200JSONResponse, len(evs))
	for i, ev := range evs {
		out[i] = watchEventDTO(ev)
	}
	return out, nil
}

// watchEventDTO returns a processed file as the API reports it.
func watchEventDTO(ev watch.Event) gen.WatchEvent {
	dto := gen.WatchEvent{
		Path:   ev.Path,
		Result: gen.WatchResult(ev.Result),
		Time:   ev.Time.UTC(),
	}
	if !ev.InfoHash.IsZero() {
		h := ev.InfoHash.String()
		dto.InfoHash = &h
	}
	if ev.Error != "" {
		msg := ev.Error
		dto.Error = &msg
	}
	return dto
}
