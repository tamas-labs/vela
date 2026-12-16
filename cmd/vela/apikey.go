package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// apikeyUsage is the help text of the apikey command, before its flags.
const apikeyUsage = `Usage:
  vela apikey show [-config file]     print the API key
  vela apikey rotate [-config file]   replace the API key and print the new one

Both open the database of the daemon, not the torrent client. Run them as the
user the daemon runs as, with the same config. A running daemon keeps the key
it read at startup: restart it after a rotate.

Flags:
`

// runAPIKey runs vela apikey show or rotate. The key goes to stdout alone,
// so that a script can read it; everything else goes to stderr.
func runAPIKey(ctx context.Context, args []string, stdout, stderr io.Writer, lookupEnv config.LookupEnvFunc) error {
	fs := flag.NewFlagSet("vela apikey", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), apikeyUsage) //nolint:errcheck // nothing to do if the help cannot be written
		fs.PrintDefaults()
	}
	configPath := fs.String("config", "", configUsage)
	// The flags may come before the command or after it.
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("apikey: missing command, want show or rotate")
	}
	cmd := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("apikey %s: unexpected arguments: %q", cmd, fs.Args())
	}
	if cmd != "show" && cmd != "rotate" {
		fs.Usage()
		return fmt.Errorf("apikey: unknown command %q, want show or rotate", cmd)
	}

	cfg, err := config.Load(*configPath, lookupEnv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// The command is quiet: only warnings and errors are logged, e.g. of a
	// migration.
	if cfg.SlogLevel() < slog.LevelWarn {
		cfg.LogLevel = "warn"
	}
	logger := cfg.NewLogger(stderr)

	db, err := openDatabase(ctx, cfg, logger)
	if err != nil {
		return err
	}
	if cmd == "show" {
		err = showAPIKey(ctx, db, cfg, stdout, stderr)
	} else {
		err = rotateAPIKey(ctx, db, cfg, stdout, stderr)
	}
	return errors.Join(err, closeDB(db))
}

// openDatabase opens the database of the daemon. DataDir must exist: a
// command does not create it, so that a wrong config does not leave a new,
// empty database behind.
func openDatabase(ctx context.Context, cfg config.Config, logger *slog.Logger) (*sqlite.DB, error) {
	fi, err := os.Stat(cfg.DataDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("DataDir %s does not exist; start the daemon once, or give its config with -config", cfg.DataDir)
	case err != nil:
		return nil, fmt.Errorf("DataDir: %w", err)
	case !fi.IsDir():
		return nil, fmt.Errorf("DataDir %s is not a directory", cfg.DataDir)
	}
	db, err := sqlite.Open(ctx, filepath.Join(cfg.DataDir, sqlite.FileName), logger.With("component", "store"))
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	return db, nil
}

// showAPIKey prints the key the daemon checks. With no key yet, it makes the
// one the daemon would make at its first start.
func showAPIKey(ctx context.Context, db *sqlite.DB, cfg config.Config, stdout, stderr io.Writer) error {
	key, created, err := service.APIKey(ctx, db, cfg.APIKey)
	if err != nil {
		return fmt.Errorf("api key: %w", err)
	}
	if created {
		if _, err := fmt.Fprintln(stderr, "vela: there was no API key yet; created one"); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintln(stdout, key)
	return err
}

// rotateAPIKey saves a new key and prints it. A key from the config is not
// rotated: it is changed in the config.
func rotateAPIKey(ctx context.Context, db *sqlite.DB, cfg config.Config, stdout, stderr io.Writer) error {
	key, err := service.RotateAPIKey(ctx, db, cfg.APIKey)
	if errors.Is(err, service.ErrAPIKeyFromConfig) {
		return errors.New("apikey rotate: the API key is set in the config (APIKey or VELA_API_KEY); change it there and restart the daemon")
	}
	if err != nil {
		return fmt.Errorf("api key: %w", err)
	}
	if _, err := fmt.Fprintln(stdout, key); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stderr, "vela: API key replaced; restart the daemon, it accepts the old key until then")
	return err
}
