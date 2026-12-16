package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/tamas-labs/vela/internal/api/gen"
)

// errNotImplemented is returned by the endpoints that are not implemented
// yet; the handler answers it with 501.
var errNotImplemented = errors.New("not implemented")

// Server implements the endpoints of api/openapi.yaml, through the strict
// server interface generated from it. Until the endpoints are written, each
// one returns errNotImplemented.
type Server struct{}

// The compiler checks that Server implements every endpoint of the spec, with
// the request and response types generated from it.
var _ gen.StrictServerInterface = (*Server)(nil)

// NewServer returns a Server.
func NewServer() *Server {
	return &Server{}
}

// Handler returns the routing of the API, with the handlers of s behind it.
func (s *Server) Handler() http.Handler {
	return handler(s)
}

// handler returns the routing of the API for ssi. A request the generated code
// cannot bind is answered with 400, an endpoint that is not implemented with
// 501, and any other error with 500.
func handler(ssi gen.StrictServerInterface) http.Handler {
	strict := gen.NewStrictHandlerWithOptions(ssi, nil, gen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  badRequest,
		ResponseErrorHandlerFunc: responseError,
	})
	return gen.HandlerWithOptions(strict, gen.StdHTTPServerOptions{
		ErrorHandlerFunc: badRequest,
	})
}

// badRequest answers a request whose parameters or body cannot be bound.
func badRequest(w http.ResponseWriter, _ *http.Request, err error) {
	writeError(w, http.StatusBadRequest, gen.ErrorCodeInvalidInput, err.Error())
}

// responseError answers an error returned by an endpoint.
func responseError(w http.ResponseWriter, _ *http.Request, err error) {
	if errors.Is(err, errNotImplemented) {
		writeError(w, http.StatusNotImplemented, gen.ErrorCodeNotImplemented, "not implemented yet")
		return
	}
	writeError(w, http.StatusInternalServerError, gen.ErrorCodeInternal, "internal error")
}

// GetHealth tells whether the daemon is up.
func (s *Server) GetHealth(context.Context, gen.GetHealthRequestObject) (gen.GetHealthResponseObject, error) {
	return nil, errNotImplemented
}

// GetVersion returns the version of the daemon and of the API.
func (s *Server) GetVersion(context.Context, gen.GetVersionRequestObject) (gen.GetVersionResponseObject, error) {
	return nil, errNotImplemented
}

// ListTorrents lists the torrents in the order of the queue.
func (s *Server) ListTorrents(context.Context, gen.ListTorrentsRequestObject) (gen.ListTorrentsResponseObject, error) {
	return nil, errNotImplemented
}

// AddTorrent adds a torrent from a magnet link or a .torrent file.
func (s *Server) AddTorrent(context.Context, gen.AddTorrentRequestObject) (gen.AddTorrentResponseObject, error) {
	return nil, errNotImplemented
}

// GetTorrent returns a torrent.
func (s *Server) GetTorrent(context.Context, gen.GetTorrentRequestObject) (gen.GetTorrentResponseObject, error) {
	return nil, errNotImplemented
}

// DeleteTorrent removes a torrent, and its files if asked.
func (s *Server) DeleteTorrent(context.Context, gen.DeleteTorrentRequestObject) (gen.DeleteTorrentResponseObject, error) {
	return nil, errNotImplemented
}

// ListTorrentFiles lists the files of a torrent.
func (s *Server) ListTorrentFiles(context.Context, gen.ListTorrentFilesRequestObject) (gen.ListTorrentFilesResponseObject, error) {
	return nil, errNotImplemented
}

// PauseTorrent pauses a torrent.
func (s *Server) PauseTorrent(context.Context, gen.PauseTorrentRequestObject) (gen.PauseTorrentResponseObject, error) {
	return nil, errNotImplemented
}

// ResumeTorrent resumes a torrent.
func (s *Server) ResumeTorrent(context.Context, gen.ResumeTorrentRequestObject) (gen.ResumeTorrentResponseObject, error) {
	return nil, errNotImplemented
}

// RedownloadTorrent checks the pieces of a torrent again and downloads the
// missing ones.
func (s *Server) RedownloadTorrent(context.Context, gen.RedownloadTorrentRequestObject) (gen.RedownloadTorrentResponseObject, error) {
	return nil, errNotImplemented
}

// ListFolders lists the subfolders of a folder under the download root.
func (s *Server) ListFolders(context.Context, gen.ListFoldersRequestObject) (gen.ListFoldersResponseObject, error) {
	return nil, errNotImplemented
}

// GetStats returns the totals of the daemon.
func (s *Server) GetStats(context.Context, gen.GetStatsRequestObject) (gen.GetStatsResponseObject, error) {
	return nil, errNotImplemented
}
