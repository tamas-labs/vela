package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/service"
)

// errNotImplemented is returned by the endpoints that are not implemented
// yet; it is answered with 501.
var errNotImplemented = errors.New("not implemented")

// APIVersion is the version of the API, info.version of api/openapi.yaml.
const APIVersion = "1.2.0"

// The timeouts of the HTTP server. ReadTimeout leaves time to upload a
// .torrent file.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 60 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 120 * time.Second
)

// EngineState is what /health and /stats need of the service to tell about
// the torrent client; *service.Service implements it.
type EngineState interface {
	// EngineAvailable reports whether the torrent client can be reached.
	EngineAvailable() bool
	// EngineInfo describes the torrent client.
	EngineInfo() engine.Info
}

var _ EngineState = (*service.Service)(nil)

// Options configure a Server.
type Options struct {
	// Version is the version of the daemon, for /health and /version.
	Version string
	// APIKey is the key every request but GET /api/v1/health must send in the
	// X-API-Key header. Empty lets no such request through.
	APIKey string
	// Engine serves /health and engine of /stats. Every server but one in a test of other
	// endpoints needs it.
	Engine EngineState
	// Torrents serves the endpoints of the torrents and the counts of
	// /stats. Every server but one in a test of other endpoints needs it.
	Torrents Torrents
	// DownloadRoot serves /folders and the space of /stats. Every server but
	// one in a test of other endpoints needs it.
	DownloadRoot DownloadRoot
	// Settings serves /settings and altSpeedActive of /stats. Every server
	// but one in a test of other endpoints needs it.
	Settings Settings
	// Watch serves /watch. Every server but one in a test of other
	// endpoints needs it.
	Watch Watch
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
	version  string
	apiKey   string
	engine   EngineState
	torrents Torrents
	root     DownloadRoot
	settings Settings
	watch    Watch
	started  time.Time
	logger   *slog.Logger
}

// The compiler checks that Server implements every endpoint of the spec, with
// the request and response types generated from it.
var _ gen.StrictServerInterface = (*Server)(nil)

// NewServer returns a Server.
func NewServer(opts Options) *Server {
	s := &Server{
		version:  opts.Version,
		apiKey:   opts.APIKey,
		engine:   opts.Engine,
		torrents: opts.Torrents,
		root:     opts.DownloadRoot,
		settings: opts.Settings,
		watch:    opts.Watch,
		started:  opts.Started,
		logger:   opts.Logger,
	}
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

// GetHealth tells that the daemon is up, and with a 503 if its torrent
// client is not.
func (s *Server) GetHealth(context.Context, gen.GetHealthRequestObject) (gen.GetHealthResponseObject, error) {
	health := gen.Health{
		Status:        gen.HealthStatusOK,
		Version:       s.version,
		UptimeSeconds: s.uptime(),
	}
	if !s.engine.EngineAvailable() {
		health.Status = gen.HealthStatusEngineUnavailable
		return gen.GetHealth503JSONResponse(health), nil
	}
	return gen.GetHealth200JSONResponse(health), nil
}

// GetVersion returns the version of the daemon and of the API.
func (s *Server) GetVersion(context.Context, gen.GetVersionRequestObject) (gen.GetVersionResponseObject, error) {
	return gen.GetVersion200JSONResponse{Version: s.version, ApiVersion: APIVersion}, nil
}
