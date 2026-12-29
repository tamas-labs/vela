package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tamas-labs/vela/internal/config"
	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/engines"
	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store/sqlite"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// maxTorrentFile is the largest .torrent file read; real ones are far smaller.
const maxTorrentFile = 16 << 20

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
		fmt.Fprintln(os.Stderr, "vela-dev:", err)
		os.Exit(1)
	}
}

// devTag marks the torrents of vela-dev in qBittorrent, so that the daemon,
// whose tag is another one, leaves them alone.
const devTag = "vela-dev"

// removeTimeout bounds taking the torrents out of qBittorrent at the end.
const removeTimeout = 10 * time.Second

// options are the command line settings of run.
type options struct {
	configPath string
	engine     string // in place of the one of the configuration; empty: no
	dest       string
	seed       bool
	persist    bool
	interval   time.Duration
	sources    []service.Source
}

// run adds the torrents and reports on them until they are complete (or,
// with -seed, until ctx is cancelled). Status lines go to stdout, logs to
// stderr.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, lookupEnv config.LookupEnvFunc) (err error) {
	opts, err := parseArgs(args, stdout, stderr)
	if err != nil || opts == nil {
		return err
	}

	cfg, err := config.Load(opts.configPath, withEngine(lookupEnv, opts.engine))
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := errors.Join(cfg.EnsureDirs(), cfg.CheckEngine()); err != nil {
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

	// As in vela, a signal during the start lets the start finish (adding
	// the torrents included), then ends the run the normal way, in watch,
	// rather than failing a step halfway.
	startCtx := context.WithoutCancel(ctx)

	// Without -persist vela-dev keeps no state between runs: its database
	// is a temporary file, so it neither reads nor changes the daemon's
	// vela.db. With -persist it is the daemon's vela.db: the torrents saved
	// there are restored here too, and the ones added here stay for vela.
	dbDir := cfg.DataDir
	if !opts.persist {
		tmp, err := os.MkdirTemp("", "vela-dev-*")
		if err != nil {
			return fmt.Errorf("database: %w", err)
		}
		defer func() {
			if rerr := os.RemoveAll(tmp); rerr != nil {
				err = errors.Join(err, fmt.Errorf("database: %w", rerr))
			}
		}()
		dbDir = tmp
	}
	db, err := sqlite.Open(startCtx, filepath.Join(dbDir, sqlite.FileName), logger.With("component", "store"))
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("database: %w", cerr))
		}
	}()

	engOpts := engines.Options{Logger: logger.With("component", "torrent")}
	if !opts.persist {
		engOpts.Tag = devTag
	}
	eng, err := engines.New(startCtx, cfg, engOpts)
	if err != nil {
		return fmt.Errorf("torrent client: %w", err)
	}
	defer func() {
		if cerr := eng.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("torrent client: %w", cerr))
		}
	}()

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
		return fmt.Errorf("service: %w", err)
	}
	defer func() {
		// Nothing runs on the service any more: no operation to wait for.
		if cerr := svc.Close(context.Background()); cerr != nil {
			err = errors.Join(err, fmt.Errorf("service: %w", cerr))
		}
	}()

	out := &printer{w: stdout}
	hashes := make([]engine.InfoHash, 0, len(opts.sources))
	if !opts.persist {
		defer func() { err = errors.Join(err, removeAdded(eng, svc, hashes)) }()
	}
	for _, src := range opts.sources {
		t, err := svc.Add(startCtx, src, opts.dest, false)
		if err != nil {
			if opts.persist && errors.Is(err, engine.ErrAlreadyExists) {
				return fmt.Errorf("%w (it is saved in the database of vela already; vela resumes it)", err)
			}
			return err
		}
		hashes = append(hashes, t.InfoHash)
		out.printf("added %s (%s) to %s, %s\n", displayName(t.Status), t.InfoHash, t.SavePath, t.State)
	}
	if out.err != nil {
		return out.err
	}

	return watch(ctx, svc, hashes, opts, out)
}

// withEngine returns lookupEnv with the engine of the -engine flag, if it was
// given, in the variable that selects the engine, so that it is checked like
// the rest of the configuration.
func withEngine(lookupEnv config.LookupEnvFunc, name string) config.LookupEnvFunc {
	if name == "" {
		return lookupEnv
	}
	return func(key string) (string, bool) {
		if key == "VELA_ENGINE" {
			return name, true
		}
		return lookupEnv(key)
	}
}

// removeAdded takes the torrents out of an engine whose torrent client keeps
// them itself (qBittorrent), where they would go on running; their files stay.
// Any other engine forgets them when it is closed.
func removeAdded(eng engine.Engine, svc *service.Service, hashes []engine.InfoHash) error {
	if _, ok := eng.(engine.Reconciler); !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout)
	defer cancel()
	var errs []error
	for _, hash := range hashes {
		if err := svc.Remove(ctx, hash, false); err != nil {
			errs = append(errs, fmt.Errorf("take torrent %s out of the torrent client: %w", hash, err))
		}
	}
	return errors.Join(errs...)
}

// parseArgs parses the command line. It returns nil options, and no error,
// when only the version was asked for.
func parseArgs(args []string, stdout, stderr io.Writer) (*options, error) {
	fs := flag.NewFlagSet("vela-dev", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		// Like PrintDefaults, the usage ignores write errors.
		_, _ = fmt.Fprintf(fs.Output(), "usage: vela-dev [flags] magnet-link|file.torrent ...\n\n")
		fs.PrintDefaults()
	}
	opts := &options{}
	showVersion := fs.Bool("version", false, "print the version and exit")
	fs.StringVar(&opts.configPath, "config", "", "path to the YAML config `file` (optional; VELA_ environment variables override it)")
	fs.StringVar(&opts.engine, "engine", "", "torrent `engine`, qbittorrent or anacrolix (default: Engine of the configuration)")
	fs.StringVar(&opts.dest, "dest", "", "save `directory` relative to DownloadDir, created if missing (default: DownloadDir itself)")
	fs.BoolVar(&opts.seed, "seed", false, "keep seeding after the downloads complete, until interrupted")
	fs.BoolVar(&opts.persist, "persist", false, "save the torrents in the database of vela (in DataDir), so vela restores them; vela must not be running")
	fs.DurationVar(&opts.interval, "interval", time.Second, "time between status lines")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	if *showVersion {
		_, err := fmt.Fprintf(stdout, "vela-dev %s\n", version)
		return nil, err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return nil, errors.New("no magnet link or .torrent file given")
	}
	if opts.interval <= 0 {
		return nil, fmt.Errorf("-interval %s is invalid, want a positive duration", opts.interval)
	}
	for _, arg := range fs.Args() {
		src, err := readSource(arg)
		if err != nil {
			return nil, err
		}
		opts.sources = append(opts.sources, src)
	}
	return opts, nil
}

// readSource turns an argument into a source: a magnet link as it is,
// anything else as the path of a .torrent file.
func readSource(arg string) (service.Source, error) {
	if strings.HasPrefix(arg, "magnet:") {
		return service.Source{Magnet: arg}, nil
	}
	f, err := os.Open(arg)
	if err != nil {
		return service.Source{}, fmt.Errorf("torrent file: %w", err)
	}
	defer func() { _ = f.Close() }() // read only: a close error loses nothing
	data, err := io.ReadAll(io.LimitReader(f, maxTorrentFile+1))
	if err != nil {
		return service.Source{}, fmt.Errorf("torrent file %s: %w", arg, err)
	}
	if len(data) > maxTorrentFile {
		return service.Source{}, fmt.Errorf("torrent file %s is larger than %s", arg, formatBytes(maxTorrentFile))
	}
	return service.Source{Torrent: data}, nil
}

// watch prints the status of the torrents every interval. Without -seed it
// returns when all of them are complete; with -seed, when ctx is cancelled.
// A torrent stopped by an error ends it with that error, and so does a
// failed write to stdout.
func watch(ctx context.Context, svc *service.Service, hashes []engine.InfoHash, opts *options, out *printer) error {
	start := time.Now()
	ticker := time.NewTicker(opts.interval)
	defer ticker.Stop()
	done := false
	for {
		select {
		case <-ctx.Done():
			if opts.seed && done {
				out.printf("stopped seeding\n")
				out.peakRSS()
				return out.err
			}
			out.peakRSS()
			return errors.New("interrupted before the downloads completed")
		case <-ticker.C:
		}

		elapsed := time.Since(start).Truncate(time.Second)
		complete := 0
		for _, hash := range hashes {
			t, err := svc.Get(ctx, hash)
			if err != nil {
				if ctx.Err() != nil {
					break // reported at the top of the loop
				}
				return err
			}
			out.printf("%s\n", statusLine(elapsed, t))
			if t.State == engine.StateError {
				return fmt.Errorf("%s: %s", displayName(t.Status), t.Error)
			}
			if t.State == engine.StateSeeding {
				complete++
			}
		}

		if complete == len(hashes) && !done {
			done = true
			out.printf("complete in %s\n", elapsed)
			out.peakRSS()
			if !opts.seed {
				return out.err
			}
			out.printf("seeding; press Ctrl+C to stop\n")
		}
		if out.err != nil {
			return out.err
		}
	}
}

// statusLine formats one torrent's status, e.g.
//
//	[1m05s rss 41.2 MiB] debian.iso  downloading  45.2% of 754.0 MiB  down 11.3 MiB/s  up 0 B/s  peers 23
func statusLine(elapsed time.Duration, t service.Torrent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s", elapsed)
	if rss, ok := memory("VmRSS"); ok {
		fmt.Fprintf(&b, " rss %s", formatBytes(rss))
	}
	fmt.Fprintf(&b, "] %s  %s  %.1f%%", displayName(t.Status), t.State, t.Progress*100)
	if t.Size > 0 {
		fmt.Fprintf(&b, " of %s", formatBytes(t.Size))
	}
	fmt.Fprintf(&b, "  down %s/s  up %s/s  peers %d", formatBytes(t.DownloadRate), formatBytes(t.UploadRate), t.Peers)
	return b.String()
}

// displayName is the torrent's name, or its info hash while it has none.
func displayName(st engine.Status) string {
	if st.Name != "" {
		return st.Name
	}
	return st.InfoHash.String()
}

// printer writes the status output and keeps the first write error, so that
// a closed stdout (a broken pipe, say) ends the run.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, args...)
	}
}

// peakRSS prints the peak resident memory of the process, where the system
// reports it (Linux).
func (p *printer) peakRSS() {
	if peak, ok := memory("VmHWM"); ok {
		p.printf("peak RSS %s\n", formatBytes(peak))
	}
}

// memory reads a field of /proc/self/status in bytes, e.g. VmRSS (resident
// memory now) or VmHWM (its peak). It reports false where /proc is missing.
func memory(field string) (int64, bool) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	return parseProcStatus(string(data), field)
}

// parseProcStatus finds a "Field:   1234 kB" line in the text of
// /proc/<pid>/status and returns the value in bytes.
func parseProcStatus(status, field string) (int64, bool) {
	for line := range strings.Lines(status) {
		rest, ok := strings.CutPrefix(line, field+":")
		if !ok {
			continue
		}
		var kb int64
		if _, err := fmt.Sscanf(strings.TrimSpace(rest), "%d kB", &kb); err != nil {
			return 0, false
		}
		return kb << 10, true
	}
	return 0, false
}

// formatBytes formats a byte count with a binary unit, e.g. 11.3 MiB.
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, exp := float64(n)/unit, 0
	for value >= unit && exp < 4 {
		value /= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", value, "KMGTP"[exp])
}
