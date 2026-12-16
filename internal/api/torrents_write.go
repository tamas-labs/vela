package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// maxPathField bounds the path field of the form; a save path is short.
const maxPathField = 4 << 10

// AddTorrent adds a torrent from a magnet link or a .torrent file and
// answers with it, and with its URL in the Location header.
func (s *Server) AddTorrent(ctx context.Context, req gen.AddTorrentRequestObject) (gen.AddTorrentResponseObject, error) {
	src, dir, err := addRequest(req)
	if err != nil {
		return nil, err
	}
	t, err := s.torrents.Add(ctx, src, dir)
	if err != nil {
		return nil, err
	}
	dto := torrentDTO(t)
	return gen.AddTorrent201JSONResponse{
		Body:    dto,
		Headers: gen.AddTorrent201ResponseHeaders{Location: "/api/v1/torrents/" + dto.Id},
	}, nil
}

// addRequest returns the torrent to add and its save path from the JSON or
// the multipart body. The generated code sets neither for another content
// type.
func addRequest(req gen.AddTorrentRequestObject) (service.Source, string, error) {
	switch {
	case req.JSONBody != nil:
		if req.JSONBody.Magnet == "" {
			return service.Source{}, "", fmt.Errorf("%w: magnet is empty", engine.ErrInvalidInput)
		}
		dir := ""
		if req.JSONBody.Path != nil {
			dir = *req.JSONBody.Path
		}
		return service.Source{Magnet: req.JSONBody.Magnet}, dir, nil
	case req.MultipartBody != nil:
		return readAddForm(req.MultipartBody)
	default:
		return service.Source{}, "", fmt.Errorf("%w: the body must be application/json or multipart/form-data", engine.ErrInvalidInput)
	}
}

// readAddForm reads the form of a .torrent file part by part: the file, at
// most as large as the body may be (see limitBody), and the save path. The
// spec knows no other field, so one is refused. A body over the limit fails
// with the *http.MaxBytesError of limitBody, answered with 413.
func readAddForm(r *multipart.Reader) (service.Source, string, error) {
	var src service.Source
	var dir string
	var haveFile, havePath bool
	for {
		// NextPart skips what is left of the part before.
		part, err := r.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return service.Source{}, "", formError(err)
		}
		switch name := part.FormName(); {
		case name == "file" && haveFile, name == "path" && havePath:
			return service.Source{}, "", fmt.Errorf("%w: the form has more than one %s field", engine.ErrInvalidInput, name)
		case name == "file":
			if src.Torrent, err = io.ReadAll(part); err != nil {
				return service.Source{}, "", formError(err)
			}
			haveFile = true
		case name == "path":
			data, err := io.ReadAll(io.LimitReader(part, maxPathField+1))
			if err != nil {
				return service.Source{}, "", formError(err)
			}
			if len(data) > maxPathField {
				return service.Source{}, "", fmt.Errorf("%w: path is longer than %d bytes", engine.ErrInvalidInput, maxPathField)
			}
			dir, havePath = string(data), true
		default:
			return service.Source{}, "", fmt.Errorf("%w: the form has an unknown field %q", engine.ErrInvalidInput, name)
		}
	}
	if len(src.Torrent) == 0 {
		return service.Source{}, "", fmt.Errorf("%w: the form has no .torrent file in its file field", engine.ErrInvalidInput)
	}
	return src, dir, nil
}

// formError is a failed read of the form: a broken body, or one over the
// limit, whose *http.MaxBytesError classify finds in it.
func formError(err error) error {
	return fmt.Errorf("%w: read the form: %w", engine.ErrInvalidInput, err)
}

// PauseTorrent pauses a torrent and answers with it.
func (s *Server) PauseTorrent(ctx context.Context, req gen.PauseTorrentRequestObject) (gen.PauseTorrentResponseObject, error) {
	t, err := s.change(ctx, req.Id, s.torrents.Pause)
	if err != nil {
		return nil, err
	}
	return gen.PauseTorrent200JSONResponse(t), nil
}

// ResumeTorrent resumes a torrent and answers with it.
func (s *Server) ResumeTorrent(ctx context.Context, req gen.ResumeTorrentRequestObject) (gen.ResumeTorrentResponseObject, error) {
	t, err := s.change(ctx, req.Id, s.torrents.Resume)
	if err != nil {
		return nil, err
	}
	return gen.ResumeTorrent200JSONResponse(t), nil
}

// RedownloadTorrent starts the check of a torrent's data and answers with
// the torrent at once, before the check ends.
func (s *Server) RedownloadTorrent(ctx context.Context, req gen.RedownloadTorrentRequestObject) (gen.RedownloadTorrentResponseObject, error) {
	t, err := s.change(ctx, req.Id, s.torrents.Redownload)
	if err != nil {
		return nil, err
	}
	return gen.RedownloadTorrent202JSONResponse(t), nil
}

// change calls fn on the torrent with the given id and returns the torrent
// as it is afterwards.
func (s *Server) change(ctx context.Context, id string, fn func(context.Context, engine.InfoHash) error) (gen.Torrent, error) {
	hash, err := engine.ParseInfoHash(id)
	if err != nil {
		return gen.Torrent{}, err
	}
	if err := fn(ctx, hash); err != nil {
		return gen.Torrent{}, err
	}
	t, err := s.torrents.Get(ctx, hash)
	if err != nil {
		return gen.Torrent{}, err
	}
	return torrentDTO(t), nil
}

// DeleteTorrent removes a torrent, and its files if deleteFiles is true.
func (s *Server) DeleteTorrent(ctx context.Context, req gen.DeleteTorrentRequestObject) (gen.DeleteTorrentResponseObject, error) {
	hash, err := engine.ParseInfoHash(req.Id)
	if err != nil {
		return nil, err
	}
	deleteFiles := req.Params.DeleteFiles != nil && *req.Params.DeleteFiles
	if err := s.torrents.Remove(ctx, hash, deleteFiles); err != nil {
		return nil, err
	}
	return gen.DeleteTorrent204Response{}, nil
}
