package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/tamas-labs/vela/internal/api/gen"
	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/service"
)

// watchUsage is the help text of the watch command, before its flags.
const watchUsage = `Usage:
  vela watch rescan [-config file]   look through the download root for the
                                     .torrent files the watch folder missed

It calls the running daemon at ListenAddr with the API key that vela apikey
show prints, and returns once the daemon has started the rescan, which runs in
the background; GET /api/v1/watch/events lists the files it processed. Run it
as the user the daemon runs as, with the same config, e.g. from cron or the
Task Scheduler of DSM.

Flags:
`

// rescanTimeout bounds the call to the daemon.
const rescanTimeout = 10 * time.Second

// runWatch runs vela watch rescan.
func runWatch(ctx context.Context, args []string, stdout, stderr io.Writer, lookupEnv config.LookupEnvFunc) error {
	fs := flag.NewFlagSet("vela watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), watchUsage) //nolint:errcheck // nothing to do if the help cannot be written
		fs.PrintDefaults()
	}
	configPath := fs.String("config", "", configUsage)
	// The flags may come before the command or after it.
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("watch: missing command, want rescan")
	}
	cmd := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("watch %s: unexpected arguments: %q", cmd, fs.Args())
	}
	if cmd != "rescan" {
		fs.Usage()
		return fmt.Errorf("watch: unknown command %q, want rescan", cmd)
	}

	cfg, err := config.Load(*configPath, lookupEnv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if cfg.SlogLevel() < slog.LevelWarn {
		cfg.LogLevel = "warn"
	}
	key, err := daemonAPIKey(ctx, cfg, cfg.NewLogger(stderr))
	if err != nil {
		return err
	}
	if err := rescan(ctx, daemonAddr(cfg.ListenAddr), key); err != nil {
		return fmt.Errorf("watch rescan: %w", err)
	}
	_, err = fmt.Fprintln(stdout, "vela: rescan started; GET /api/v1/watch/events lists the files it processes")
	return err
}

// daemonAPIKey returns the key the daemon checks, as vela apikey show does.
func daemonAPIKey(ctx context.Context, cfg config.Config, logger *slog.Logger) (string, error) {
	if cfg.APIKey != "" {
		return cfg.APIKey, nil
	}
	db, err := openDatabase(ctx, cfg, logger)
	if err != nil {
		return "", err
	}
	key, _, err := service.APIKey(ctx, db, cfg.APIKey)
	if err != nil {
		err = fmt.Errorf("api key: %w", err)
	}
	return key, errors.Join(err, closeDB(db))
}

// daemonAddr returns the address to reach the daemon at that listens on
// listenAddr: the loopback for a daemon that listens on every address.
func daemonAddr(listenAddr string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return listenAddr // the config is validated; not reached
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return net.JoinHostPort(host, port)
}

// rescan calls POST /api/v1/watch/rescan of the daemon at addr.
func rescan(ctx context.Context, addr, key string) error {
	ctx, cancel := context.WithTimeout(ctx, rescanTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/api/v1/watch/rescan", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach the daemon at %s; is it running, with this config? %w", addr, err)
	}
	defer res.Body.Close() //nolint:errcheck // the status is what matters
	if res.StatusCode == http.StatusAccepted {
		return nil
	}
	var body gen.Error
	// At most a small error body; a body that is not one is reported by its
	// status alone.
	_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&body)
	switch body.Error.Code {
	case gen.ErrorCodeWatchDisabled:
		return errors.New("the watch folder is off; turn it on with WatchFolder.Enabled in the config, or watchFolder.enabled through PATCH /api/v1/settings")
	case gen.ErrorCodeUnauthorized:
		return fmt.Errorf("the daemon at %s refused the API key; is it running with this config?", addr)
	}
	if body.Error.Message != "" {
		return fmt.Errorf("the daemon answered %s: %s", res.Status, body.Error.Message)
	}
	return fmt.Errorf("the daemon answered %s", res.Status)
}
