package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"strings"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// maxPathField bounds the path field of the form; a save path is short.
const maxPathField = 4 << 10

// maxPausedField bounds the paused field of the form, true or false.
const maxPausedField = len("false")

// addRequest is a torrent to add, as the body of addTorrent gives it.
type addRequest struct {
	src    service.Source
	dir    string
	paused bool
}

// AddTorrent adds a torrent from a magnet link or a .torrent file and
// answers with it, and with its URL in the Location header.
func (s *Server) AddTorrent(ctx context.Context, req gen.AddTorrentRequestObject) (gen.AddTorrentResponseObject, error) {
	add, err := readAddRequest(req)
	if err != nil {
		return nil, err
	}
	t, err := s.torrents.Add(ctx, add.src, add.dir, add.paused)
	if err != nil {
		return nil, err
	}
	dto := torrentDTO(t)
	return gen.AddTorrent201JSONResponse{
		Body:    dto,
		Headers: gen.AddTorrent201ResponseHeaders{Location: "/api/v1/torrents/" + dto.Id},
	}, nil
}

// readAddRequest returns the torrent to add, its save path and whether it is
// added paused, from the JSON or the multipart body. The generated code sets
// neither for another content type.
func readAddRequest(req gen.AddTorrentRequestObject) (addRequest, error) {
	switch {
	case req.JSONBody != nil:
		body := req.JSONBody
		if body.Magnet == "" {
			return addRequest{}, fmt.Errorf("%w: magnet is empty", engine.ErrInvalidInput)
		}
		add := addRequest{src: service.Source{Magnet: body.Magnet}}
		if body.Path != nil {
			add.dir = *body.Path
		}
		if body.Paused != nil {
			add.paused = *body.Paused
		}
		return add, nil
	case req.MultipartBody != nil:
		return readAddForm(req.MultipartBody)
	default:
		return addRequest{}, fmt.Errorf("%w: the body must be application/json or multipart/form-data", engine.ErrInvalidInput)
	}
}

// readAddForm reads the form of a .torrent file part by part: the file, at
// most as large as the body may be (see limitBody), the save path and the
// pause. The spec knows no other field, so one is refused. A body over the
// limit fails with the *http.MaxBytesError of limitBody, answered with 413.
func readAddForm(r *multipart.Reader) (addRequest, error) {
	var add addRequest
	seen := make(map[string]bool)
	for {
		// NextPart skips what is left of the part before.
		part, err := r.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return addRequest{}, formError(err)
		}
		name := part.FormName()
		if seen[name] {
			return addRequest{}, fmt.Errorf("%w: the form has more than one %s field", engine.ErrInvalidInput, name)
		}
		switch name {
		case "file":
			if add.src.Torrent, err = io.ReadAll(part); err != nil {
				return addRequest{}, formError(err)
			}
		case "path":
			if add.dir, err = readField(part, name, maxPathField); err != nil {
				return addRequest{}, err
			}
		case "paused":
			value, err := readField(part, name, maxPausedField)
			if err != nil {
				return addRequest{}, err
			}
			switch value {
			case "true", "false":
				add.paused = value == "true"
			default:
				return addRequest{}, fmt.Errorf("%w: paused is %q, want true or false", engine.ErrInvalidInput, value)
			}
		default:
			return addRequest{}, fmt.Errorf("%w: the form has an unknown field %q", engine.ErrInvalidInput, name)
		}
		seen[name] = true
	}
	if len(add.src.Torrent) == 0 {
		return addRequest{}, fmt.Errorf("%w: the form has no .torrent file in its file field", engine.ErrInvalidInput)
	}
	return add, nil
}

// readField reads a text field of the form of at most limit bytes.
func readField(part *multipart.Part, name string, limit int) (string, error) {
	var b strings.Builder
	if _, err := io.Copy(&b, io.LimitReader(part, int64(limit)+1)); err != nil {
		return "", formError(err)
	}
	if b.Len() > limit {
		return "", fmt.Errorf("%w: %s is longer than %d bytes", engine.ErrInvalidInput, name, limit)
	}
	return b.String(), nil
}

// formError is a failed read of the form: a broken body, or one over the
// limit, whose *http.MaxBytesError classify finds in it.
func formError(err error) error {
	return fmt.Errorf("%w: read the form: %w", engine.ErrInvalidInput, err)
}

// UpdateTorrent changes what the body has of a torrent, its place in the
// queue, and answers with the torrent. The body is decoded here, strictly:
// see decodeStrict.
func (s *Server) UpdateTorrent(ctx context.Context, req gen.UpdateTorrentRequestObject) (gen.UpdateTorrentResponseObject, error) {
	hash, err := engine.ParseInfoHash(req.Id)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, fmt.Errorf("%w: no body", engine.ErrInvalidInput)
	}
	var patch gen.TorrentPatch
	if err := decodeStrict(*req.Body, &patch); err != nil {
		return nil, err
	}
	if pos := patch.QueuePosition; pos != nil {
		if *pos < 1 {
			return nil, fmt.Errorf("%w: queuePosition: %d is less than 1", engine.ErrInvalidInput, *pos)
		}
		if err := s.torrents.Move(ctx, hash, int64(*pos)); err != nil {
			return nil, err
		}
	}
	t, err := s.torrents.Get(ctx, hash)
	if err != nil {
		return nil, err
	}
	return gen.UpdateTorrent200JSONResponse(torrentDTO(t)), nil
}

// SelectTorrentFiles chooses the files of a torrent to download and answers
// with its files. The body is decoded here, strictly: see decodeStrict.
func (s *Server) SelectTorrentFiles(ctx context.Context, req gen.SelectTorrentFilesRequestObject) (gen.SelectTorrentFilesResponseObject, error) {
	hash, err := engine.ParseInfoHash(req.Id)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, fmt.Errorf("%w: no body", engine.ErrInvalidInput)
	}
	var sel gen.FileSelection
	if err := decodeStrict(*req.Body, &sel); err != nil {
		return nil, err
	}
	if err := s.torrents.SetFileSelection(ctx, hash, sel.Selected); err != nil {
		return nil, err
	}
	list, err := s.files(ctx, hash)
	if err != nil {
		return nil, err
	}
	return gen.SelectTorrentFiles200JSONResponse(list), nil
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
