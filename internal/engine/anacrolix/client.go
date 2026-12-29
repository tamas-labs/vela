package anacrolix

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime/debug"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"

	"github.com/tamas-labs/vela/internal/engine"
)

// Name is the name of the engine, in the configuration and in Info.
const Name = "anacrolix"

// modulePath is the module whose version Info reports.
const modulePath = "github.com/anacrolix/torrent"

// Options configures the torrent client.
type Options struct {
	// DataDir holds the piece completion database. It is created if missing.
	DataDir string
	// DownloadDir is the base directory of the default storage. Each torrent
	// gets its own save path later; this is only the fallback.
	DownloadDir string
	// PeerPort is the TCP port of the peer connections and, with DHT, the UDP
	// port of the hash table. 0 picks a free port (tests); Port reports the
	// one in use.
	PeerPort int
	// ListenHost is the address to listen on; empty means every interface.
	// An IPv4 address turns IPv6 off, so tests can stay on 127.0.0.1.
	ListenHost string
	// MaxConnsPerTorrent limits the established peer connections of one
	// torrent.
	MaxConnsPerTorrent int
	// DHT enables the distributed hash table.
	DHT bool
	// Logger receives the client's logs; nil discards them.
	Logger *slog.Logger

	// For tests: how often rates are sampled (default one second), and a hook
	// to change the client configuration, e.g. to limit the upload rate.
	sampleInterval time.Duration
	configure      func(*torrent.ClientConfig)
}

func (o Options) validate() error {
	var errs []error
	if o.DataDir == "" {
		errs = append(errs, errors.New("DataDir is empty"))
	}
	if o.DownloadDir == "" {
		errs = append(errs, errors.New("DownloadDir is empty"))
	}
	if o.PeerPort < 0 || o.PeerPort > 65535 {
		errs = append(errs, fmt.Errorf("PeerPort %d is out of range", o.PeerPort))
	}
	if o.MaxConnsPerTorrent < 1 {
		errs = append(errs, fmt.Errorf("MaxConnsPerTorrent %d is less than 1", o.MaxConnsPerTorrent))
	}
	if o.ListenHost != "" && net.ParseIP(o.ListenHost) == nil {
		errs = append(errs, fmt.Errorf("ListenHost %q is not an IP address", o.ListenHost))
	}
	return errors.Join(errs...)
}

// Engine implements engine.Engine with an anacrolix/torrent client.
type Engine struct {
	client     *torrent.Client
	storage    storage.ClientImplCloser
	completion *pieceCompletion
	dirs       *saveDirs
	logger     *slog.Logger
	// maxConns is the connection limit a resumed torrent gets back.
	maxConns int
	// down and up are the client's rate limiters; SetRateLimits changes
	// their limits, never their bursts (see clientConfig).
	down, up *rate.Limiter

	mu       sync.Mutex
	torrents map[engine.InfoHash]*entry
	order    []*entry // in the order they were added
	closed   bool
	// wg tracks the goroutines that wait for the metadata of a torrent.
	wg sync.WaitGroup

	stopSampler chan struct{}
	samplerDone chan struct{}

	closeOnce sync.Once
	closeErr  error
}

var _ engine.Engine = (*Engine)(nil)

// New starts the client: it opens the piece completion database in DataDir
// and listens on PeerPort. ctx is checked before each step; starting the
// client itself cannot be cancelled. Close releases everything.
func New(ctx context.Context, opts Options) (*Engine, error) {
	if err := opts.validate(); err != nil {
		return nil, fmt.Errorf("torrent client options: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	// The piece completion database is opened explicitly. The anacrolix
	// default depends on build tags and falls back to an in-memory map with
	// only a warning; after a restart every piece would be hashed again. Its
	// bolt database does not sync to disk, so ours does (see
	// pieceCompletion).
	completion, err := openCompletion(opts.DataDir, logger)
	if err != nil {
		return nil, fmt.Errorf("open piece completion database in %s: %w", opts.DataDir, err)
	}
	dirs := newSaveDirs()
	store := storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: opts.DownloadDir,
		// Every torrent is saved under its own SavePath, given to Add. One
		// storage serves them all, so they share the piece completion.
		TorrentDirMaker: dirs.dir,
		PieceCompletion: completion,
		// Classic file I/O instead of mmap: mapped pages count towards the
		// RSS of the daemon, and a file changed by another process on the
		// NAS (SMB, indexing) would crash it with SIGBUS.
		DisableMmap: true,
		Logger:      logger,
	})
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(err, closeStorage(store))
	}

	cfg := clientConfig(opts, store, logger)
	client, err := torrent.NewClient(cfg)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("start torrent client: %w", err), closeStorage(store))
	}

	e := &Engine{
		client:     client,
		storage:    store,
		completion: completion,
		dirs:       dirs,
		logger:     logger,
		maxConns:   opts.MaxConnsPerTorrent,
		down:       cfg.DownloadRateLimiter,
		up:         cfg.UploadRateLimiter,
		torrents:   make(map[engine.InfoHash]*entry),

		stopSampler: make(chan struct{}),
		samplerDone: make(chan struct{}),
	}
	interval := opts.sampleInterval
	if interval <= 0 {
		interval = defaultSampleInterval
	}
	go func() {
		defer close(e.samplerDone)
		every(interval, e.stopSampler, e.sample)
	}()
	logger.Info("torrent client started", "port", e.Port(), "dht", opts.DHT)
	return e, nil
}

// clientConfig builds the anacrolix configuration from opts.
func clientConfig(opts Options, store storage.ClientImpl, logger *slog.Logger) *torrent.ClientConfig {
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = store
	cfg.Slogger = logger

	cfg.ListenPort = opts.PeerPort
	if host := opts.ListenHost; host != "" {
		cfg.ListenHost = func(string) string { return host }
		if ip := net.ParseIP(host); ip.To4() != nil {
			cfg.DisableIPv6 = true
		}
	}
	// Port forwarding (UPnP, NAT-PMP) is configured by hand on the router.
	cfg.NoDefaultPortForwarding = true

	// Keep uploading after a torrent is complete.
	cfg.Seed = true

	cfg.EstablishedConnsPerTorrent = opts.MaxConnsPerTorrent
	cfg.HalfOpenConnsPerTorrent = min(cfg.HalfOpenConnsPerTorrent, opts.MaxConnsPerTorrent)

	cfg.NoDHT = !opts.DHT

	// Peers connect over TCP only. In the pure Go uTP of anacrolix
	// (go-utp, v0.1.0 included) a transfer stops for good once the receiver
	// falls behind by its 1 MiB buffer: under a download limit, or on a slow
	// disk. A torrent whose peers are on such connections would stall.
	cfg.DisableUTP = true

	// The rate limiters exist from the start, without a limit: anacrolix
	// takes no download limiter later. See downloadBurst and SetRateLimits.
	cfg.DownloadRateLimiter = rate.NewLimiter(rate.Inf, downloadBurst)
	cfg.UploadRateLimiter = rate.NewLimiter(rate.Inf, cfg.MaxAllocPeerRequestDataPerConn)
	if opts.configure != nil {
		opts.configure(cfg)
	}
	return cfg
}

// Port returns the BitTorrent port the client listens on.
func (e *Engine) Port() int {
	return e.client.LocalPort()
}

// Available reports whether the engine is not closed: the torrent client runs
// in this process.
func (e *Engine) Available() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.closed
}

// Info returns the version of the anacrolix/torrent module in the binary.
func (e *Engine) Info() engine.Info {
	return engine.Info{Name: Name, Version: moduleVersion(debug.ReadBuildInfo())}
}

// moduleVersion finds the version of anacrolix/torrent in the build
// information of the binary, or returns unknown.
func moduleVersion(info *debug.BuildInfo, ok bool) string {
	if ok {
		for _, dep := range info.Deps {
			if dep.Path != modulePath {
				continue
			}
			if dep.Replace != nil {
				dep = dep.Replace
			}
			if dep.Version != "" {
				return dep.Version
			}
		}
	}
	return "unknown"
}

// Close stops the client, closes every peer connection and the piece
// completion database. Calling it again returns the first result.
func (e *Engine) Close() error {
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		e.mu.Unlock()
		close(e.stopSampler)
		<-e.samplerDone

		var errs []error
		for _, err := range e.client.Close() {
			errs = append(errs, fmt.Errorf("close torrent client: %w", err))
		}
		<-e.client.Closed()
		// Closing the client closes every torrent, which ends the goroutines
		// waiting for metadata.
		e.wg.Wait()
		// The client does not close a storage it was given.
		errs = append(errs, closeStorage(e.storage))
		e.closeErr = errors.Join(errs...)
		e.logger.Info("torrent client stopped")
	})
	return e.closeErr
}

func closeStorage(s storage.ClientImplCloser) error {
	if err := s.Close(); err != nil {
		return fmt.Errorf("close piece completion database: %w", err)
	}
	return nil
}
