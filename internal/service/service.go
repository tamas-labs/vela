package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/tamas-labs/vela/internal/engine"
)

// ErrInvalidPath means a directory given relative to the download root is
// absolute, leads outside the root, or runs through a symbolic link or a file.
// Test for it with errors.Is.
var ErrInvalidPath = errors.New("invalid path")

// Service is the business logic on top of an engine.Engine. It is safe for
// concurrent use.
type Service struct {
	eng  engine.Engine
	dir  string   // absolute path of the download root
	root *os.Root // the download root; every file system access goes through it

	mu   sync.Mutex
	dirs map[engine.InfoHash]string // save directory relative to the root, slash-separated
}

// Source is a torrent to add: exactly one of Magnet and Torrent is set.
type Source struct {
	// Magnet is a magnet link.
	Magnet string
	// Torrent is the content of a .torrent file.
	Torrent []byte
}

// Torrent is the status of a torrent as the service reports it.
type Torrent struct {
	engine.Status
	// Dir is the save directory relative to the download root, with forward
	// slashes; "" is the root itself.
	Dir string
}

// New returns a service that saves every torrent under downloadDir, the
// download root. The root must exist; the service never creates it.
//
// The caller keeps ownership of eng: Close does not close it.
func New(eng engine.Engine, downloadDir string) (*Service, error) {
	dir, err := filepath.Abs(downloadDir)
	if err != nil {
		return nil, fmt.Errorf("download root %s: %w", downloadDir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open download root: %w", err)
	}
	return &Service{
		eng:  eng,
		dir:  dir,
		root: root,
		dirs: make(map[engine.InfoHash]string),
	}, nil
}

// Close releases the download root. It does not close the engine.
func (s *Service) Close() error {
	if err := s.root.Close(); err != nil {
		return fmt.Errorf("close download root: %w", err)
	}
	return nil
}

// Add adds a torrent that saves its files under dir, a directory relative to
// the download root ("" is the root). Missing directories are created.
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

	st, err := s.eng.Add(ctx, engine.AddRequest{
		Magnet:   src.Magnet,
		Torrent:  src.Torrent,
		SavePath: filepath.Join(s.dir, rel),
	})
	if err != nil {
		return Torrent{}, fmt.Errorf("add torrent: %w", err)
	}

	stored := slashDir(rel)
	s.mu.Lock()
	s.dirs[st.InfoHash] = stored
	s.mu.Unlock()
	return Torrent{Status: st, Dir: stored}, nil
}

// Get returns the status of one torrent. It passes on the errors of
// engine.Engine.Get, e.g. engine.ErrNotFound.
func (s *Service) Get(ctx context.Context, hash engine.InfoHash) (Torrent, error) {
	st, err := s.eng.Get(ctx, hash)
	if err != nil {
		return Torrent{}, fmt.Errorf("get torrent: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return Torrent{Status: st, Dir: s.dirs[hash]}, nil
}

// List returns every torrent, oldest first.
func (s *Service) List(ctx context.Context) ([]Torrent, error) {
	sts, err := s.eng.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list torrents: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := make([]Torrent, len(sts))
	for i, st := range sts {
		ts[i] = Torrent{Status: st, Dir: s.dirs[st.InfoHash]}
	}
	return ts, nil
}
