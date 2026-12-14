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
	"syscall"

	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/engine/anacrolix"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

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
	// daemon the normal way, rather than failing a step halfway.
	startCtx := context.WithoutCancel(ctx)

	// The database comes first: a failed migration stops the daemon before
	// the torrent client starts.
	db, err := sqlite.Open(startCtx, filepath.Join(cfg.DataDir, sqlite.FileName), logger.With("component", "store"))
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}

	eng, err := anacrolix.New(ctx, anacrolix.Options{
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

	logger.Info("stopping")
	// The service first: it stops writing to the engine and the database.
	if err := svc.Close(); err != nil {
		return errors.Join(fmt.Errorf("service: %w", err), closeEngine(eng), closeDB(db))
	}
	if err := eng.Close(); err != nil {
		return errors.Join(fmt.Errorf("torrent client: %w", err), closeDB(db))
	}
	if err := closeDB(db); err != nil {
		return err
	}
	logger.Info("stopped")
	return nil
}

// closeEngine closes the torrent client, for an error path.
func closeEngine(eng *anacrolix.Engine) error {
	if err := eng.Close(); err != nil {
		return fmt.Errorf("torrent client: %w", err)
	}
	return nil
}

// closeDB closes the database, after the torrent client.
func closeDB(db *sqlite.DB) error {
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
