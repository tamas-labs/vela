package service

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/schedule"
	"github.com/tamas-labs/vela/internal/store"
)

// ErrInvalidPath means a directory given relative to the download root is
// absolute, leads outside the root, or runs through a symbolic link or a file.
// Test for it with errors.Is.
var ErrInvalidPath = errors.New("invalid path")

// defaultPollInterval is how often the service checks the torrents for what
// the engine does not announce.
const defaultPollInterval = time.Second

// Options configures a Service.
type Options struct {
	// DownloadDir is the download root that every torrent is saved under. It
	// must exist; the service never creates it.
	DownloadDir string
	// MaxActiveDownloads is how many torrents may download at once, from 1
	// to 20. Seeding torrents do not count. A limit saved in the store by
	// UpdateSettings overrides it.
	MaxActiveDownloads int
	// DownloadRateLimit and UploadRateLimit limit the rates of all the
	// torrents together, in bytes per second; 0 is no limit. Limits saved in
	// the store by UpdateSettings override them.
	DownloadRateLimit int64
	UploadRateLimit   int64
	// AltSpeed are the alternative rate limits, by the time of day. Their
	// fields saved in the store by UpdateSettings override these. The zero
	// value is off, on every day, the whole day.
	AltSpeed AltSpeed
	// Location is the zone of the clock of AltSpeed. Nil means UTC.
	Location *time.Location
	// SeedRatioLimit and SeedTimeLimitMinutes are the seed limits: a
	// seeding torrent is paused once it has uploaded SeedRatioLimit times
	// its size, or SeedTimeLimitMinutes minutes after its download
	// completed. 0 is no limit; a SeedRatioLimit is otherwise at least 0.1.
	// Limits saved in the store by UpdateSettings override them.
	SeedRatioLimit       float64
	SeedTimeLimitMinutes int
	// WatchFolder are the settings of the watch folder. Their fields saved
	// in the store by UpdateSettings override these. An empty
	// ProcessedAction is ProcessedKeep.
	WatchFolder WatchFolder
	// AutoRedownloadMissing downloads the missing files of a completed
	// torrent again on its own; see Service. A value saved in the store by
	// UpdateSettings overrides it.
	AutoRedownloadMissing bool
	// MinFreeSpaceBytes is the threshold of the free space guard, in bytes;
	// see Service. 0 is off. A value saved in the store by UpdateSettings
	// overrides it.
	MinFreeSpaceBytes int64
	// PollInterval is how often the service looks for what the engine does
	// not announce: downloads that finished or failed, to start the next one,
	// and the metadata of magnet links, to save it. Each round also checks
	// whether the alternative rate limits apply. Zero means one second.
	PollInterval time.Duration
	// Logger receives the service's events. Nil discards them.
	Logger *slog.Logger

	// freeSpace returns the space on the volume of a directory, for the
	// tests; nil is statfs.
	freeSpace func(dir string) (Space, error)
}

// Service is the business logic on top of an engine.Engine. It is safe for
// concurrent use.
//
// It keeps a download queue: at most MaxActiveDownloads torrents are in
// StateMetadata or StateDownloading at once. A torrent over the limit is added
// to the engine paused and reported as StateQueued; when a download finishes,
// fails, is paused or is removed, the queue starts the next one: the one
// with the lowest QueuePos, which Move changes. Torrents paused by the user
// stay paused.
//
// Every change the user makes, and the metadata, completion and errors the
// engine reports, are saved in the store at once, so a sudden stop loses
// nothing. The uploaded bytes are counted every round of the poll loop and
// saved once a minute and by Close. The changes and the writes run one at a
// time; Get and List do not wait for the writes of the poll loop. New puts
// the saved torrents back in the engine. Close waits for the running
// operations and refuses new ones with ErrShuttingDown.
//
// The seed limits pause a seeding torrent that has seeded enough (see
// Settings); they are checked once a minute, with the save. Resume exempts
// such a torrent from them for good.
//
// With AutoRedownloadMissing on, the selected files of the completed
// torrents are checked after New has restored the torrents, every hour, and
// at once when UpdateSettings turns it on: whether each is there with its
// full size; the files are not read. A torrent with a missing file is
// downloaded again by Redownload, through the queue. If the download root is
// missing or cannot be read, or files are missing from more than half of at
// least 3 checked torrents, it is likely a volume that is not mounted:
// nothing is downloaded again, and a warning is logged. One check runs at a
// time, in a goroutine of its own, without holding the locks during its file
// system calls; Close stops it.
//
// The free space guard keeps the downloads from filling the volume of the
// download root. With MinFreeSpaceBytes set, the poll loop reads the free
// space every 30 seconds, and UpdateSettings at once when it changes the
// threshold. Below the threshold the guard turns on: the torrents in
// StateMetadata or StateDownloading are paused with PauseLowDiskSpace, which
// is saved, so they stay paused after a restart; the queue starts none, and
// a torrent added, resumed or downloaded again waits in the queue. Seeding
// goes on, as it does not write. Once the free space is more than 1 GiB over
// the threshold, or the threshold is 0, the guard turns off and the torrents
// it paused go into the queue, which starts them in their order. One the
// user paused stays paused. If the free space cannot be read, the guard
// stays as it is; where the system cannot tell (anything but Linux), it is
// off.
type Service struct {
	eng    engine.Engine
	store  store.Store
	dir    string         // absolute path of the download root
	root   *os.Root       // the download root; every file system access goes through it
	loc    *time.Location // the zone of the clock of AltSpeed
	logger *slog.Logger

	stop chan struct{} // closed by Close to stop the poll loop and the check of missing files
	done chan struct{} // closed when the poll loop has returned
	// missingDone is closed when the loop of the check of missing files has
	// returned.
	missingDone chan struct{}

	// opsMu guards the fields below: the operations running, so Close can
	// wait for them.
	opsMu   sync.Mutex
	closing bool          // set by Close; no new operation starts
	running int           // operations between begin and end
	drained chan struct{} // closed once closing is set and running is 0
	// abort is cancelled when Close stops waiting for the operations; it
	// cancels their contexts and that of the poll loop.
	abort       context.Context
	cancelAbort context.CancelFunc

	// opMu serializes the operations that change torrents and the rounds
	// of the poll loop, across their engine and store calls: each finds the
	// engine, the store and the entries in agreement, and two calls cannot
	// both take the last free slot.
	opMu sync.Mutex
	// mu guards what Get, List, Files and Settings read: the settings, the
	// torrents map, and the dir, queuePos, queued, paused, completedAt,
	// uploaded, pauseReason and broken fields of an entry. Those change only under opMu and mu both, the other fields
	// below and of an entry under opMu alone.
	// An operation that changes torrents holds both for its whole run; the
	// poll loop takes mu only while it starts queued torrents or changes
	// what mu guards, so Get and List, which read-lock it, do not wait for
	// the poll's store writes. A function named ...Locked runs with opMu
	// held, and with mu too if it changes what mu guards.
	mu       sync.RWMutex
	settings Settings
	// changed is closed and replaced when the settings change; see
	// SettingsChanged.
	changed  chan struct{}
	torrents map[engine.InfoHash]*entry
	queue    []engine.InfoHash // the queued torrents, the next to start first
	// restoring is set until every saved torrent has been put back in the
	// engine, under opMu; see restoreRowsLocked.
	restoring bool

	// The rate limits the engine has, once set, and the last failure to
	// set them; under opMu. See applyRateLimitsLocked.
	limits    engine.RateLimits
	limitsSet bool
	limitsErr string
	// altActive is whether the alternative rate limits apply, as last
	// decided under opMu; AltSpeedActive reads it without a lock.
	altActive atomic.Bool
	// autoRedownload is whether AutoRedownloadMissing is on, which the loop
	// of the check of missing files reads without a lock; set under mu.
	autoRedownload atomic.Bool
	// checkNow asks that loop for a check at once; it holds one request.
	checkNow chan struct{}

	// freeSpace reads the space on the volume of a directory.
	freeSpace func(dir string) (Space, error)
	// lowSpace is whether the free space guard is on, set under opMu and mu;
	// LowDiskSpaceActive reads it without a lock.
	lowSpace atomic.Bool
	// spaceErr is the last error of freeSpace that was logged, under opMu.
	spaceErr string
}

// lock takes opMu and mu, for an operation that changes torrents; unlock
// releases them.
func (s *Service) lock() {
	s.opMu.Lock()
	s.mu.Lock()
}

func (s *Service) unlock() {
	s.mu.Unlock()
	s.opMu.Unlock()
}

// entry is what the service knows about a torrent beyond the engine. Get and
// List report it without reading the store.
type entry struct {
	dir      string // save directory relative to the root, slash-separated
	queuePos int64  // the saved place in the order of the torrents, from 1
	queued   bool   // held back by the queue; paused in the engine
	paused   bool   // paused by the user; the queue does not start it
	// completedAt is when the download completed, in UTC, as saved; zero
	// until then.
	completedAt time.Time
	// uploaded is how much of the torrent was uploaded, over every run of
	// the daemon: the saved count, with what the engine's counter grew by
	// since (see countUpload).
	uploaded int64
	// pauseReason is why the service paused the torrent on its own, as
	// saved; "" if it did not.
	pauseReason PauseReason

	// downloading is set while the torrent was last seen in StateMetadata
	// or StateDownloading: neither paused nor queued, it takes a download
	// slot. The poll loop and the calls that start or stop the torrent keep
	// it, so the queue asks the engine only about these torrents.
	downloading bool

	// What the store has, so each is saved once; completedAt above is the
	// third.
	hasMeta     bool   // the metainfo
	lastErr     string // the last error
	uploadSaved int64  // the uploaded bytes

	// engUploaded is the engine's upload counter of the torrent at the
	// last reading.
	engUploaded int64
	// seedExempt is set, as saved, when the seed limits skip the torrent:
	// the user resumed it after a seed limit paused it.
	seedExempt bool
	// skipFiles are the skipped files, as saved; nil if every file is
	// selected.
	skipFiles []int

	// broken is set for a saved torrent that could not be restored, or
	// whose removal has not finished: it is not in the engine, and this is
	// the status reported for it.
	broken *engine.Status
	// removing is set with broken when the torrent is removed but its saved
	// row is not deleted yet; the poll loop tries again.
	removing bool
	// waiting is set with broken for a saved torrent whose restore, or
	// whose removal, waits for the torrent client; see waitLocked.
	waiting bool
}

// Source is a torrent to add: exactly one of Magnet and Torrent is set.
type Source struct {
	// Magnet is a magnet link.
	Magnet string
	// Torrent is the content of a .torrent file.
	Torrent []byte
}

// Torrent is the status of a torrent as the service reports it: the engine's
// status, with StateQueued for a torrent the queue holds back, and what the
// service keeps of it.
type Torrent struct {
	engine.Status
	// Dir is the save directory relative to the download root, with forward
	// slashes; "" is the root itself.
	Dir string
	// QueuePos is the torrent's place in the order of the torrents, from 1:
	// the queue starts the lowest first. A removal leaves a gap, which the
	// next Move closes.
	QueuePos int64
	// Paused is set when the user paused the torrent; it can be set in
	// StateError too.
	Paused bool
	// CompletedAt is when the download completed, in UTC; zero until then.
	CompletedAt time.Time
	// UploadedBytes is how much of the torrent was uploaded, over every run
	// of the daemon. It is counted every round of the poll loop.
	UploadedBytes int64
	// PauseReason says why a torrent in StatePaused is paused: PauseUser if
	// the user paused it, which overrides the others, otherwise the reason
	// of the service. It is empty in the other states.
	PauseReason PauseReason
}

// New returns a service and starts its queue. First it puts the torrents
// saved in st back in eng, in their order: a paused torrent stays paused, a
// completed one seeds, and the others go through the download queue. A
// torrent that cannot be restored is reported in StateError (see
// ErrNotRestored) and the others still start. If the torrent client becomes
// unavailable meanwhile, the torrents left are restored once it is back; until
// then they are in StateError too, and Add and every operation on them return
// an error matching engine.ErrUnavailable. The caller keeps ownership of
// eng and st: Close closes neither, and the caller closes them after Close.
func New(ctx context.Context, eng engine.Engine, st store.Store, opts Options) (*Service, error) {
	if opts.AltSpeed == (AltSpeed{}) {
		opts.AltSpeed.Days = schedule.AllDays
	}
	if opts.WatchFolder.ProcessedAction == "" {
		opts.WatchFolder.ProcessedAction = ProcessedKeep
	}
	def := Settings{
		MaxActiveDownloads:   opts.MaxActiveDownloads,
		DownloadRateLimit:    opts.DownloadRateLimit,
		UploadRateLimit:      opts.UploadRateLimit,
		AltSpeed:             opts.AltSpeed,
		SeedRatioLimit:       opts.SeedRatioLimit,
		SeedTimeLimitMinutes: opts.SeedTimeLimitMinutes,
		WatchFolder:          opts.WatchFolder,

		AutoRedownloadMissing: opts.AutoRedownloadMissing,
		MinFreeSpaceBytes:     opts.MinFreeSpaceBytes,
	}
	if err := def.validate(); err != nil {
		return nil, fmt.Errorf("options: %w", err)
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultPollInterval
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Location == nil {
		opts.Location = time.UTC
	}
	if opts.freeSpace == nil {
		opts.freeSpace = statfs
	}
	settings, err := loadSettings(ctx, st, def, opts.Logger)
	if err != nil {
		return nil, err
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
		eng:     eng,
		store:   st,
		dir:     dir,
		root:    root,
		loc:     opts.Location,
		logger:  opts.Logger,
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		drained: make(chan struct{}),

		torrents: make(map[engine.InfoHash]*entry),
		settings: settings,
		changed:  make(chan struct{}),

		missingDone: make(chan struct{}),
		checkNow:    make(chan struct{}, 1),
		freeSpace:   opts.freeSpace,
	}
	// Close cancels abort; ctx only bounds New.
	s.abort, s.cancelAbort = context.WithCancel(context.Background())
	// Before the torrents start: they transfer within the limits at once.
	s.applyRateLimitsLocked(ctx)
	if err := s.restore(ctx); err != nil {
		s.cancelAbort()
		return nil, errors.Join(err, s.closeRoot())
	}
	s.autoRedownload.Store(settings.AutoRedownloadMissing)
	go s.poll(opts.PollInterval)
	go s.checkMissingLoop()
	return s, nil
}

// closeRoot releases the download root.
func (s *Service) closeRoot() error {
	if err := s.root.Close(); err != nil {
		return fmt.Errorf("close download root: %w", err)
	}
	return nil
}

// Add adds a torrent that saves its files under dir, a directory relative to
// the download root ("" is the root). Missing directories are created. With
// paused the torrent is added paused by the user, as if Pause had been
// called at once, so its files can be selected before anything is
// downloaded. Otherwise, if MaxActiveDownloads torrents are already
// downloading, or while the free space guard is on, the torrent is queued.
// The torrent is saved in the store; if
// that fails, it is taken out of the engine again and Add returns the error.
//
// It returns an error matching ErrInvalidPath if dir is not inside the root,
// and passes on the errors of engine.Engine.Add.
func (s *Service) Add(ctx context.Context, src Source, dir string, paused bool) (Torrent, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return Torrent{}, err
	}
	defer end()
	rel, err := cleanDir(dir)
	if err != nil {
		return Torrent{}, err
	}
	if err := s.makeDir(rel); err != nil {
		return Torrent{}, err
	}

	s.lock()
	defer s.unlock()
	if s.restoring {
		// The torrent may be one that still waits.
		return Torrent{}, fmt.Errorf("add torrent: the saved torrents are not all restored yet: %w", engine.ErrUnavailable)
	}
	queue := false
	if !paused {
		active, err := s.activeLocked(ctx)
		if err != nil {
			return Torrent{}, err
		}
		queue = active >= s.settings.MaxActiveDownloads || s.lowSpace.Load()
	}
	st, err := s.eng.Add(ctx, engine.AddRequest{
		Magnet:   src.Magnet,
		Torrent:  src.Torrent,
		SavePath: filepath.Join(s.dir, rel),
		Paused:   paused || queue,
	})
	if err != nil {
		return Torrent{}, fmt.Errorf("add torrent: %w", err)
	}
	// The engine has parsed the source and knows the info hash; now the row.
	saved, err := s.store.CreateTorrent(ctx, store.Torrent{
		InfoHash: st.InfoHash,
		Name:     st.Name,
		Magnet:   src.Magnet,
		MetaInfo: src.Torrent,
		SavePath: slashDir(rel),
		Paused:   paused,
		AddedAt:  st.AddedAt,
	})
	if err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			err = fmt.Errorf("%w: %w", engine.ErrAlreadyExists, err)
		}
		// Without its row the torrent would be gone after a restart, so it
		// goes out of the engine too.
		if rerr := s.eng.Remove(context.WithoutCancel(ctx), st.InfoHash, false); rerr != nil {
			err = errors.Join(err, fmt.Errorf("undo the add: %w", rerr))
		}
		return Torrent{}, fmt.Errorf("save torrent: %w", err)
	}

	ent := &entry{
		dir:         slashDir(rel),
		queuePos:    saved.QueuePos,
		paused:      paused,
		hasMeta:     saved.HasMetaInfo,
		downloading: isDownloading(st.State),
		// The engine's first reading is the base of the count.
		engUploaded: st.BytesUploaded,
	}
	s.torrents[st.InfoHash] = ent
	if queue {
		s.queueLocked(st.InfoHash, st.Name)
	}
	return ent.torrent(st), nil
}

// Get returns the status of one torrent, also of one that could not be
// restored. It returns an error matching engine.ErrNotFound for an unknown
// torrent, and passes on the other errors of engine.Engine.Get.
func (s *Service) Get(ctx context.Context, hash engine.InfoHash) (Torrent, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return Torrent{}, err
	}
	defer end()
	s.mu.RLock()
	defer s.mu.RUnlock()
	ent, err := s.lookupLocked(hash)
	if err != nil {
		return Torrent{}, fmt.Errorf("get torrent: %w", err)
	}
	if ent.broken != nil {
		return ent.torrent(*ent.broken), nil
	}
	st, err := s.eng.Get(ctx, hash)
	if err != nil {
		return Torrent{}, fmt.Errorf("get torrent: %w", err)
	}
	return ent.torrent(st), nil
}

// List returns every torrent in the order of QueuePos, with those that could
// not be restored. It reads the engine's current status and the entries, not
// the store, and does not wait for the network.
func (s *Service) List(ctx context.Context) ([]Torrent, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	s.mu.RLock()
	defer s.mu.RUnlock()
	sts, err := s.eng.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list torrents: %w", err)
	}
	ts := make([]Torrent, 0, len(s.torrents))
	for _, st := range sts {
		// The engine has only the torrents the service added: Add and
		// Remove change both under mu.
		if ent, ok := s.torrents[st.InfoHash]; ok && ent.broken == nil {
			ts = append(ts, ent.torrent(st))
		}
	}
	for _, ent := range s.torrents {
		if ent.broken != nil {
			ts = append(ts, ent.torrent(*ent.broken))
		}
	}
	slices.SortFunc(ts, func(a, b Torrent) int {
		if c := cmp.Compare(a.QueuePos, b.QueuePos); c != 0 {
			return c
		}
		return bytes.Compare(a.InfoHash[:], b.InfoHash[:])
	})
	return ts, nil
}

// EngineAvailable reports whether the torrent client can be reached; see
// engine.Engine.Available. While it cannot, Get and List report its last
// known state, and an operation that needs it returns an error matching
// engine.ErrUnavailable.
func (s *Service) EngineAvailable() bool {
	return s.eng.Available()
}

// EngineInfo describes the torrent client; see engine.Engine.Info.
func (s *Service) EngineInfo() engine.Info {
	return s.eng.Info()
}

// Files returns the files of a torrent, with which are selected; see
// engine.Engine.Files and SetFileSelection. A torrent
// that could not be restored, or whose removal has not finished, is not in
// the engine and has none. It returns an error matching engine.ErrNotFound
// for an unknown torrent.
func (s *Service) Files(ctx context.Context, hash engine.InfoHash) ([]engine.File, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	s.mu.RLock()
	defer s.mu.RUnlock()
	ent, err := s.lookupLocked(hash)
	if err != nil {
		return nil, fmt.Errorf("list the files: %w", err)
	}
	if ent.broken != nil {
		return []engine.File{}, nil
	}
	files, err := s.eng.Files(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("list the files: %w", err)
	}
	return files, nil
}

// torrent combines the engine's status with what the entry knows.
func (e *entry) torrent(st engine.Status) Torrent {
	if e.queued {
		st.State = engine.StateQueued
	}
	return Torrent{
		Status:        st,
		Dir:           e.dir,
		QueuePos:      e.queuePos,
		Paused:        e.paused,
		CompletedAt:   e.completedAt,
		UploadedBytes: e.uploaded,
		PauseReason:   e.pauseReasonIn(st.State),
	}
}
