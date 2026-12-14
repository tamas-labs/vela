package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// ErrInvalidPath means a directory given relative to the download root is
// absolute, leads outside the root, or runs through a symbolic link or a file.
// Test for it with errors.Is.
var ErrInvalidPath = errors.New("invalid path")

// defaultPollInterval is how often the queue checks for finished downloads.
const defaultPollInterval = time.Second

// Options configures a Service.
type Options struct {
	// DownloadDir is the download root that every torrent is saved under. It
	// must exist; the service never creates it.
	DownloadDir string
	// MaxActiveDownloads is how many torrents may download at once (at least
	// 1). Seeding torrents do not count.
	MaxActiveDownloads int
	// PollInterval is how often the queue looks for downloads that finished
	// or failed, to start the next one. Zero means one second.
	PollInterval time.Duration
	// Logger receives the queue's events. Nil discards them.
	Logger *slog.Logger
}

// Service is the business logic on top of an engine.Engine. It is safe for
// concurrent use.
//
// It keeps a download queue: at most MaxActiveDownloads torrents are in
// StateMetadata or StateDownloading at once. A torrent over the limit is added
// to the engine paused and reported as StateQueued; when a download finishes,
// fails, is paused or is removed, the queue starts the next one, first in
// first out. Torrents paused by the user stay paused.
type Service struct {
	eng    engine.Engine
	dir    string   // absolute path of the download root
	root   *os.Root // the download root; every file system access goes through it
	logger *slog.Logger

	stop chan struct{} // closed by Close to stop the poll loop
	done chan struct{} // closed when the poll loop has returned

	// mu guards the fields below. It is held across the engine calls that
	// start or hold back a torrent, so two calls cannot both take the last
	// free slot.
	mu        sync.Mutex
	torrents  map[engine.InfoHash]*entry
	queue     []engine.InfoHash // the queued torrents, the next to start first
	maxActive int
}

// entry is what the service knows about a torrent beyond the engine.
type entry struct {
	dir    string // save directory relative to the root, slash-separated
	queued bool   // held back by the queue; paused in the engine
	paused bool   // paused by the user; the queue does not start it
}

// Source is a torrent to add: exactly one of Magnet and Torrent is set.
type Source struct {
	// Magnet is a magnet link.
	Magnet string
	// Torrent is the content of a .torrent file.
	Torrent []byte
}

// Torrent is the status of a torrent as the service reports it: the engine's
// status, with StateQueued for a torrent the queue holds back.
type Torrent struct {
	engine.Status
	// Dir is the save directory relative to the download root, with forward
	// slashes; "" is the root itself.
	Dir string
}

// New returns a service and starts its queue. The caller keeps ownership of
// eng: Close does not close it.
func New(eng engine.Engine, opts Options) (*Service, error) {
	if opts.MaxActiveDownloads < 1 {
		return nil, fmt.Errorf("MaxActiveDownloads %d is invalid, want at least 1", opts.MaxActiveDownloads)
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultPollInterval
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	dir, err := filepath.Abs(opts.DownloadDir)
	if err != nil {
		return nil, fmt.Errorf("download root %s: %w", opts.DownloadDir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open download root: %w", err)
	}
	s := &Service{
		eng:       eng,
		dir:       dir,
		root:      root,
		logger:    opts.Logger,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
		torrents:  make(map[engine.InfoHash]*entry),
		maxActive: opts.MaxActiveDownloads,
	}
	go s.poll(opts.PollInterval)
	return s, nil
}

// Close stops the queue and releases the download root. It does not close
// the engine. The service must not be used after Close.
func (s *Service) Close() error {
	close(s.stop)
	<-s.done
	if err := s.root.Close(); err != nil {
		return fmt.Errorf("close download root: %w", err)
	}
	return nil
}

// Add adds a torrent that saves its files under dir, a directory relative to
// the download root ("" is the root). Missing directories are created. If
// MaxActiveDownloads torrents are already downloading, the torrent is queued.
//
// It returns an error matching ErrInvalidPath if dir is not inside the root,
// and passes on the errors of engine.Engine.Add.
func (s *Service) Add(ctx context.Context, src Source, dir string) (Torrent, error) {
	rel, err := cleanDir(dir)
	if err != nil {
		return Torrent{}, err
	}
	if err := s.makeDir(rel); err != nil {
		return Torrent{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	active, err := s.activeLocked(ctx)
	if err != nil {
		return Torrent{}, err
	}
	queue := active >= s.maxActive
	st, err := s.eng.Add(ctx, engine.AddRequest{
		Magnet:   src.Magnet,
		Torrent:  src.Torrent,
		SavePath: filepath.Join(s.dir, rel),
		Paused:   queue,
	})
	if err != nil {
		return Torrent{}, fmt.Errorf("add torrent: %w", err)
	}

	ent := &entry{dir: slashDir(rel), queued: queue}
	s.torrents[st.InfoHash] = ent
	if queue {
		s.queue = append(s.queue, st.InfoHash)
		s.logger.Info("torrent queued", "hash", st.InfoHash, "name", st.Name, "position", len(s.queue))
	}
	return ent.torrent(st), nil
}

// Get returns the status of one torrent. It passes on the errors of
// engine.Engine.Get, e.g. engine.ErrNotFound.
func (s *Service) Get(ctx context.Context, hash engine.InfoHash) (Torrent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.eng.Get(ctx, hash)
	if err != nil {
		return Torrent{}, fmt.Errorf("get torrent: %w", err)
	}
	return s.entryOf(hash).torrent(st), nil
}

// List returns every torrent, oldest first.
func (s *Service) List(ctx context.Context) ([]Torrent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sts, err := s.eng.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list torrents: %w", err)
	}
	ts := make([]Torrent, len(sts))
	for i, st := range sts {
		ts[i] = s.entryOf(st.InfoHash).torrent(st)
	}
	return ts, nil
}

// entryOf returns the entry of hash, or an empty one for a torrent the
// service did not add. The caller holds s.mu.
func (s *Service) entryOf(hash engine.InfoHash) *entry {
	if ent, ok := s.torrents[hash]; ok {
		return ent
	}
	return &entry{}
}

// torrent combines the engine's status with what the entry knows.
func (e *entry) torrent(st engine.Status) Torrent {
	if e.queued {
		st.State = engine.StateQueued
	}
	return Torrent{Status: st, Dir: e.dir}
}
