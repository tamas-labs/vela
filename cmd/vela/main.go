package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/engine/anacrolix"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	// drainTimeout is how long the shutdown waits for the operations
	// running on the service before it cancels them. The service then waits
	// at most 2s more.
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

// run starts the daemon and blocks until ctx is cancelled (SIGINT or SIGTERM
// in main). Logs go to stderr.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, lookupEnv config.LookupEnvFunc) error {
	fs := flag.NewFlagSet("vela", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print the version and exit")
	configPath := fs.String("config", "", "path to the YAML config `file` (optional; VELA_ environment variables override it)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %q", fs.Args())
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

	logger := newLogger(stderr, cfg)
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
		Logger:             logger.With("component", "service"),
	})
	if err != nil {
		return errors.Join(fmt.Errorf("service: %w", err), closeEngine(eng), closeDB(db))
	}

	<-ctx.Done()
	return shutdown(svc, eng, db, logger, drainTimeout, shutdownTimeout)
}

// serviceCloser is the part of the service that shutdown uses.
type serviceCloser interface {
	Close(ctx context.Context) error
}

// shutdown stops the daemon in order: the service first, which refuses new
// operations and waits up to drain for the running ones, then the torrent
// client, which saves the piece completion, then the database, which writes
// its write-ahead log back. The time it took goes in the stopped line. If
// it has not finished within limit, it returns an error naming the step it
// is in, and leaves that step running: the process is about to exit.
func shutdown(svc serviceCloser, eng, db io.Closer, logger *slog.Logger, drain, limit time.Duration) error {
	start := time.Now()
	logger.Info("stopping")
	var step atomic.Pointer[string]
	first := "service"
	step.Store(&first)
	done := make(chan error, 1)
	go func() { done <- stopAll(svc, eng, db, drain, &step) }()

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

// stopAll closes svc, eng and db, in this order. step is the service when
// it is called; stopAll sets it to the part it goes on to close.
func stopAll(svc serviceCloser, eng, db io.Closer, drain time.Duration, step *atomic.Pointer[string]) error {
	set := func(s string) { step.Store(&s) }
	ctx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	if err := svc.Close(ctx); err != nil {
		set("torrent client")
		return errors.Join(fmt.Errorf("service: %w", err), closeEngine(eng), closeDB(db))
	}
	set("torrent client")
	if err := eng.Close(); err != nil {
		set("database")
		return errors.Join(fmt.Errorf("torrent client: %w", err), closeDB(db))
	}
	set("database")
	return closeDB(db)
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

// newLogger builds the logger from the LogLevel and LogFormat of cfg.
func newLogger(w io.Writer, cfg config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.SlogLevel()}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}
