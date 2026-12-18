package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tamas-labs/vela/internal/api"
	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/engine/anacrolix"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	// drainTimeout is how long the shutdown waits for the requests of the
	// API and the operations running on the service, which are mostly the
	// same, before it cancels them. The service then waits at most 2s more.
	drainTimeout = 10 * time.Second
	// shutdownTimeout bounds the whole shutdown: past it the daemon exits
	// with an error, before the system kills it.
	shutdownTimeout = 15 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// After the first signal the default handling returns, so a second
	// Ctrl+C ends the process even if the shutdown hangs.
	context.AfterFunc(ctx, stop)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv)
	stop()
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "vela:", err)
		os.Exit(1)
	}
}

// configUsage is the usage of the -config flag, the same for the daemon and
// the commands.
const configUsage = "path to the YAML config `file` (optional; VELA_ environment variables override it)"

// usage is the start of the help text, before the flags of the daemon.
const usage = `Usage:
  vela [-config file]                 run the daemon
  vela apikey show [-config file]     print the API key
  vela apikey rotate [-config file]   replace the API key; restart the daemon after it
  vela -version                       print the version

Flags of the daemon:
`

// run starts the daemon and blocks until ctx is cancelled (SIGINT or SIGTERM
// in main), or runs the command in args. Logs go to stderr.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, lookupEnv config.LookupEnvFunc) error {
	if len(args) > 0 && args[0] == "apikey" {
		return runAPIKey(ctx, args[1:], stdout, stderr, lookupEnv)
	}

	started := time.Now()
	fs := flag.NewFlagSet("vela", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usage) //nolint:errcheck // nothing to do if the help cannot be written
		fs.PrintDefaults()
	}
	showVersion := fs.Bool("version", false, "print the version and exit")
	configPath := fs.String("config", "", configUsage)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %q; see vela -help", fs.Args())
	}

	if *showVersion {
		_, err := fmt.Fprintf(stdout, "vela %s\n", version)
		return err
	}

	cfg, err := config.Load(*configPath, lookupEnv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := cfg.EnsureDirs(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	window, err := cfg.AltSpeed.Window()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	loc, err := cfg.Location()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}

	logger := cfg.NewLogger(stderr)
	logger.Info("starting", "version", version, "config", cfg)

	// A signal during the start lets the start finish, then stops the
	// daemon the normal way, rather than failing a step halfway: every start
	// step gets startCtx, which a signal does not cancel.
	startCtx := context.WithoutCancel(ctx)

	// The database comes first: a failed migration stops the daemon before
	// the torrent client starts.
	db, err := sqlite.Open(startCtx, filepath.Join(cfg.DataDir, sqlite.FileName), logger.With("component", "store"))
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}

	// The key is read once: after vela apikey rotate the daemon goes on with
	// the old one until it is restarted, and no request reads the database
	// for it.
	apiKey, created, err := service.APIKey(startCtx, db, cfg.APIKey)
	if err != nil {
		return errors.Join(fmt.Errorf("api key: %w", err), closeDB(db))
	}
	if created {
		logger.Info("api key created; vela apikey show prints it", "component", "api")
	}

	eng, err := anacrolix.New(startCtx, anacrolix.Options{
		DataDir:            cfg.DataDir,
		DownloadDir:        cfg.DownloadDir,
		PeerPort:           cfg.PeerPort,
		MaxConnsPerTorrent: cfg.MaxConnsPerTorrent,
		DHT:                cfg.DHT,
		Logger:             logger.With("component", "torrent"),
	})
	if err != nil {
		return errors.Join(fmt.Errorf("torrent client: %w", err), closeDB(db))
	}

	svc, err := service.New(startCtx, eng, db, service.Options{
		DownloadDir:        cfg.DownloadDir,
		MaxActiveDownloads: cfg.MaxActiveDownloads,
		DownloadRateLimit:  cfg.DownloadRateLimit,
		UploadRateLimit:    cfg.UploadRateLimit,
		AltSpeed: service.AltSpeed{
			Enabled:           cfg.AltSpeed.Enabled,
			DownloadRateLimit: cfg.AltSpeed.DownloadRateLimit,
			UploadRateLimit:   cfg.AltSpeed.UploadRateLimit,
			Days:              window.Days,
			From:              window.From,
			To:                window.To,
		},
		Location:             loc,
		SeedRatioLimit:       cfg.SeedRatioLimit,
		SeedTimeLimitMinutes: cfg.SeedTimeLimitMinutes,
		Logger:               logger.With("component", "service"),
	})
	if err != nil {
		return errors.Join(fmt.Errorf("service: %w", err), closeEngine(eng), closeDB(db))
	}

	// The API comes last, once there is a service behind it. A port in use
	// stops the daemon.
	apiLogger := logger.With("component", "api")
	srv := api.NewServer(api.Options{
		Version:      version,
		APIKey:       apiKey,
		Torrents:     svc,
		DownloadRoot: svc,
		Settings:     svc,
		Started:      started,
		Logger:       apiLogger,
	}).HTTPServer(cfg.ListenAddr)
	var lc net.ListenConfig
	ln, err := lc.Listen(startCtx, "tcp", cfg.ListenAddr)
	if err != nil {
		return errors.Join(fmt.Errorf("http server: %w", err), closeService(svc, drainTimeout), closeEngine(eng), closeDB(db))
	}
	apiLogger.Info("api listening", "addr", ln.Addr().String())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		return shutdown(srv, svc, eng, db, logger, drainTimeout, shutdownTimeout)
	case err := <-served:
		// Serve returns only on an error of the listener before a shutdown.
		return errors.Join(fmt.Errorf("http server: %w", err), shutdown(srv, svc, eng, db, logger, drainTimeout, shutdownTimeout))
	}
}

// httpServer is the part of http.Server that shutdown uses.
type httpServer interface {
	Shutdown(ctx context.Context) error
	Close() error
}

// serviceCloser is the part of the service that shutdown uses.
type serviceCloser interface {
	Close(ctx context.Context) error
}

// shutdown stops the daemon in order:
//
//  1. the HTTP server, which stops taking requests and waits up to drain for
//     the running ones; past drain it closes their connections;
//  2. the service, which refuses new operations and waits for the running
//     ones for what is left of drain;
//  3. the torrent client, which saves the piece completion;
//  4. the database, which writes its write-ahead log back.
//
// The time it took goes in the stopped line. If it has not finished within
// limit, it returns an error naming the step it is in, and leaves that step
// running: the process is about to exit.
func shutdown(srv httpServer, svc serviceCloser, eng, db io.Closer, logger *slog.Logger, drain, limit time.Duration) error {
	start := time.Now()
	logger.Info("stopping")
	var step atomic.Pointer[string]
	first := "http server"
	step.Store(&first)
	done := make(chan error, 1)
	go func() { done <- stopAll(srv, svc, eng, db, logger, drain, &step) }()

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return err
		}
		logger.Info("stopped", "duration", time.Since(start).Round(time.Millisecond))
		return nil
	case <-timer.C:
		return fmt.Errorf("shutdown did not finish within %s, still stopping the %s", limit, *step.Load())
	}
}

// stopAll closes srv, svc, eng and db, in this order. step is the HTTP
// server when it is called; stopAll sets it to the part it goes on to close.
// The HTTP server and the service share the drain time.
func stopAll(srv httpServer, svc serviceCloser, eng, db io.Closer, logger *slog.Logger, drain time.Duration, step *atomic.Pointer[string]) error {
	set := func(s string) { step.Store(&s) }
	ctx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	var httpErr error
	if err := srv.Shutdown(ctx); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			logger.Warn("requests still running after the drain time, closing their connections", "drain", drain)
		} else {
			httpErr = fmt.Errorf("http server: %w", err)
		}
		if err := srv.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			httpErr = errors.Join(httpErr, fmt.Errorf("http server: %w", err))
		}
	}
	set("service")
	if err := svc.Close(ctx); err != nil {
		set("torrent client")
		return errors.Join(httpErr, fmt.Errorf("service: %w", err), closeEngine(eng), closeDB(db))
	}
	set("torrent client")
	if err := eng.Close(); err != nil {
		set("database")
		return errors.Join(httpErr, fmt.Errorf("torrent client: %w", err), closeDB(db))
	}
	set("database")
	return errors.Join(httpErr, closeDB(db))
}

// closeService closes the service, for an error path, waiting up to drain for
// its operations.
func closeService(svc serviceCloser, drain time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	if err := svc.Close(ctx); err != nil {
		return fmt.Errorf("service: %w", err)
	}
	return nil
}

// closeEngine closes the torrent client, for an error path.
func closeEngine(eng io.Closer) error {
	if err := eng.Close(); err != nil {
		return fmt.Errorf("torrent client: %w", err)
	}
	return nil
}

// closeDB closes the database, after the torrent client.
func closeDB(db io.Closer) error {
	if err := db.Close(); err != nil {
		return fmt.Errorf("database: %w", err)
	}
	return nil
}
