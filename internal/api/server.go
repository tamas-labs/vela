package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
)

// errNotImplemented is returned by the endpoints that are not implemented
// yet; it is answered with 501.
var errNotImplemented = errors.New("not implemented")

// APIVersion is the version of the API, info.version of api/openapi.yaml.
const APIVersion = "1.0.0"

// The timeouts of the HTTP server. ReadTimeout leaves time to upload a
// .torrent file.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 60 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 120 * time.Second
)

// Options configure a Server.
type Options struct {
	// Version is the version of the daemon, for /health and /version.
	Version string
	// APIKey is the key every request but GET /api/v1/health must send in the
	// X-API-Key header. Empty lets no such request through.
	APIKey string
	// Started is when the daemon started, for the uptime. Zero means when
	// NewServer is called.
	Started time.Time
	// Logger receives the access log and the errors. Nil discards them.
	Logger *slog.Logger
}

// Server implements the endpoints of api/openapi.yaml, through the strict
// server interface generated from it. The endpoints not written yet return
// errNotImplemented.
type Server struct {
	version string
	apiKey  string
	started time.Time
	logger  *slog.Logger
}

// The compiler checks that Server implements every endpoint of the spec, with
// the request and response types generated from it.
var _ gen.StrictServerInterface = (*Server)(nil)

// NewServer returns a Server.
func NewServer(opts Options) *Server {
	s := &Server{version: opts.Version, apiKey: opts.APIKey, started: opts.Started, logger: opts.Logger}
	if s.started.IsZero() {
		s.started = time.Now()
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}
	return s
}

// HTTPServer returns an http.Server for the API on addr, with the timeouts of
// the API. Its own errors (e.g. a failed TLS handshake or a broken
// connection) go to the logger at warn level.
func (s *Server) HTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
	}
}

// Handler returns the API: the routing generated from the spec, with the
// endpoints of s behind it, inside the middleware chain.
func (s *Server) Handler() http.Handler {
	return s.handler(s)
}

// handler returns the API for ssi, which the tests replace. The middleware
// chain, from the outside in:
//
//  1. withRequestID, so that every log line below has the ID;
//  2. logAccess, outside recoverPanic, so that a panic is logged as the 500
//     it becomes;
//  3. recoverPanic;
//  4. requireAPIKey, before the routing and before any body is read: without
//     the key an unknown route is a 401 as well;
//  5. limitBody;
//  6. jsonFallback, which answers an unknown route with a JSON 404 or 405;
//  7. the generated routing and the strict handlers.
//
// A request the generated code cannot bind is answered with 400 (413 for a
// body too large); an error an endpoint returns, as classify maps it.
func (s *Server) handler(ssi gen.StrictServerInterface) http.Handler {
	strict := gen.NewStrictHandlerWithOptions(ssi, nil, gen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  s.requestError,
		ResponseErrorHandlerFunc: s.writeErr,
	})
	mux := http.NewServeMux()
	gen.HandlerWithOptions(strict, gen.StdHTTPServerOptions{
		BaseRouter:       mux,
		ErrorHandlerFunc: s.requestError,
	})
	return withRequestID(s.logAccess(s.recoverPanic(s.requireAPIKey(s.limitBody(jsonFallback(mux))))))
}

// uptime returns the whole seconds since the daemon started.
func (s *Server) uptime() int64 {
	return int64(time.Since(s.started) / time.Second)
}

// GetHealth tells that the daemon is up.
func (s *Server) GetHealth(context.Context, gen.GetHealthRequestObject) (gen.GetHealthResponseObject, error) {
	return gen.GetHealth200JSONResponse{
		Status:        gen.HealthStatusOK,
		Version:       s.version,
		UptimeSeconds: s.uptime(),
	}, nil
}

// GetVersion returns the version of the daemon and of the API.
func (s *Server) GetVersion(context.Context, gen.GetVersionRequestObject) (gen.GetVersionResponseObject, error) {
	return gen.GetVersion200JSONResponse{Version: s.version, ApiVersion: APIVersion}, nil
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
