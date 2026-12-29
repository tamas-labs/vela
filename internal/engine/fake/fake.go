package fake

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/torrentmeta"
)

// Engine is the in-memory engine. The zero value is not usable; call New.
type Engine struct {
	mu       sync.Mutex
	torrents map[engine.InfoHash]*torrent
	order    []engine.InfoHash // in the order added
	closed   bool
	limits   engine.RateLimits // set by SetRateLimits
	down     bool              // set by SetAvailable
	info     engine.Info       // set by SetInfo
}

type torrent struct {
	status      engine.Status
	hasMetadata bool
	metainfo    []byte             // the .torrent file; nil until the metadata is there
	files       []torrentmeta.File // the files of the metadata
	completed   bool               // AddRequest.Completed
	// paused is set by Pause and AddRequest.Paused, and cleared by Resume:
	// a torrent in StateError keeps it, so Verify knows to stay paused.
	paused   bool
	verifies int // the calls of Verify

	// fullSize is the size of the metadata, padding included.
	fullSize int64
	// skip marks the skipped files, by their index in Files; nil if none
	// is. kept is what was downloaded of each skipped file when it was
	// skipped: the fake fills BytesCompleted into the selected files only.
	skip []bool
	kept []int64
	// pendingSkip is the AddRequest.SkipFiles of a magnet link, applied
	// once the metadata is there.
	pendingSkip []int
}

var _ engine.Engine = (*Engine)(nil)

// New returns an empty engine.
func New() *Engine {
	return &Engine{
		torrents: make(map[engine.InfoHash]*torrent),
		info:     engine.Info{Name: "fake", Version: "v0.0.0"},
	}
}

// Add parses the magnet link or .torrent file and adds the torrent. A magnet
// starts in StateMetadata, a .torrent file in StateDownloading, either in
// StatePaused if req.Paused is set.
//
// With req.Completed the files are checked once the metadata is there: for a
// .torrent file in Add, for a magnet link in GotMetadata. If every file is
// under SavePath with its length, every byte counts as downloaded and the
// torrent seeds (unless paused); if not, it goes to StateError until Resume.
func (e *Engine) Add(ctx context.Context, req engine.AddRequest) (engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return engine.Status{}, err
	}
	if err := req.Validate(); err != nil {
		return engine.Status{}, err
	}

	t := &torrent{status: engine.Status{SavePath: req.SavePath}, completed: req.Completed, paused: req.Paused}
	if req.Magnet != "" {
		hash, name, err := torrentmeta.ParseMagnet(req.Magnet)
		if err != nil {
			return engine.Status{}, err
		}
		t.status.InfoHash, t.status.Name = hash, name
		t.pendingSkip = slices.Clone(req.SkipFiles)
	} else {
		meta, err := torrentmeta.Parse(req.Torrent)
		if err != nil {
			return engine.Status{}, err
		}
		t.status.InfoHash, t.status.Name, t.status.Size = meta.InfoHash, meta.Name, meta.Size
		t.hasMetadata = true
		t.metainfo = bytes.Clone(req.Torrent)
		t.files, t.fullSize = meta.Files, meta.Size
		if err := t.setSkip(req.SkipFiles); err != nil {
			return engine.Status{}, err
		}
	}
	t.status.State = t.runningState()
	if req.Paused {
		t.status.State = engine.StatePaused
	}
	if t.completed && t.hasMetadata {
		t.checkFiles()
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return engine.Status{}, engine.ErrClosed
	}
	if e.down {
		return engine.Status{}, engine.ErrUnavailable
	}
	if _, ok := e.torrents[t.status.InfoHash]; ok {
		return engine.Status{}, fmt.Errorf("add %s: %w", t.status.InfoHash, engine.ErrAlreadyExists)
	}
	t.status.AddedAt = req.AddedAt
	if t.status.AddedAt.IsZero() {
		t.status.AddedAt = time.Now()
	}
	e.torrents[t.status.InfoHash] = t
	e.order = append(e.order, t.status.InfoHash)
	return t.status, nil
}

// checkFiles checks the selected files of a completed torrent: if they are
// all there, so is every byte of them; if not, the torrent goes to
// StateError.
func (t *torrent) checkFiles() {
	if err := missingFiles(t.status.SavePath, t.selectedFiles()); err != nil {
		t.status.State = engine.StateError
		t.status.Error = err.Error()
		return
	}
	t.status.BytesCompleted = t.status.Size
	if t.status.Size > 0 {
		t.status.Progress = 1
	}
	if t.status.State != engine.StatePaused {
		t.status.State = t.runningState()
	}
}

// runningState is the state of a torrent that is not paused.
func (t *torrent) runningState() engine.State {
	switch {
	case !t.hasMetadata:
		return engine.StateMetadata
	case t.status.Size > 0 && t.status.BytesCompleted >= t.status.Size:
		return engine.StateSeeding
	default:
		return engine.StateDownloading
	}
}

// listed calls fn with each file that Files lists, the padding left out, and
// its index in Files.
func (t *torrent) listed(fn func(i int, f torrentmeta.File)) {
	i := 0
	for _, f := range t.files {
		if f.Padding {
			continue
		}
		fn(i, f)
		i++
	}
}

// skipped reports whether the file at index i of Files is skipped.
func (t *torrent) skipped(i int) bool {
	return t.skip != nil && t.skip[i]
}

// selectedFiles returns the files that are not skipped, the padding
// included.
func (t *torrent) selectedFiles() []torrentmeta.File {
	if t.skip == nil {
		return t.files
	}
	var files []torrentmeta.File
	t.listed(func(i int, f torrentmeta.File) {
		if !t.skip[i] {
			files = append(files, f)
		}
	})
	return files
}

// fileDone returns how much of each file of Files is downloaded: the bytes
// of Status.BytesCompleted fill the selected files from the first on, and a
// skipped file keeps what it had when it was skipped. With no file skipped
// the padding takes its share too, as Size counts it.
func (t *torrent) fileDone() []int64 {
	var done []int64
	left := t.status.BytesCompleted
	i := 0
	for _, f := range t.files {
		switch {
		case f.Padding:
			if t.skip == nil {
				left -= f.Length
			}
			continue
		case t.skipped(i):
			done = append(done, t.kept[i])
		default:
			done = append(done, min(f.Length, max(left, 0)))
			left -= f.Length
		}
		i++
	}
	return done
}

// setSkip skips the files of Files at the indexes of skip and selects the
// others, as Engine.SetFileSelection does: Size becomes the total of the
// selected files, and BytesCompleted what is downloaded of them.
func (t *torrent) setSkip(skip []int) error {
	n := 0
	t.listed(func(int, torrentmeta.File) { n++ })
	marks := make([]bool, n)
	for _, i := range skip {
		if i < 0 || i >= n {
			return fmt.Errorf("%w: file index %d is out of range: the torrent has %d files", engine.ErrInvalidInput, i, n)
		}
		marks[i] = true
	}
	if n > 0 && len(skip) > 0 && !slices.Contains(marks, false) {
		return fmt.Errorf("%w: every file is skipped", engine.ErrInvalidInput)
	}

	done := t.fileDone()
	kept := make([]int64, n)
	var size, completed, padding int64
	allDone := true
	t.listed(func(i int, f torrentmeta.File) {
		if marks[i] {
			kept[i] = done[i]
			return
		}
		size += f.Length
		completed += done[i]
		allDone = allDone && done[i] >= f.Length
	})
	for _, f := range t.files {
		if f.Padding {
			padding += f.Length
		}
	}
	if len(skip) == 0 {
		t.skip, t.kept = nil, nil
		t.status.Size = t.fullSize
		if allDone {
			completed += padding
		}
	} else {
		t.skip, t.kept = marks, kept
		t.status.Size = size
	}
	t.status.BytesCompleted = completed
	t.status.Progress = 0
	if t.status.Size > 0 {
		t.status.Progress = float64(completed) / float64(t.status.Size)
	}
	return nil
}

// applyPendingSkip skips the files of AddRequest.SkipFiles of a magnet link,
// now that the metadata is there; an index out of range is ignored.
func (t *torrent) applyPendingSkip() {
	n := 0
	t.listed(func(int, torrentmeta.File) { n++ })
	skip := slices.DeleteFunc(t.pendingSkip, func(i int) bool { return i < 0 || i >= n })
	t.pendingSkip = nil
	if err := t.setSkip(skip); err != nil {
		// Every file skipped: they are all downloaded instead.
		_ = t.setSkip(nil)
	}
}

// lookup returns the torrent with the given hash. The caller holds e.mu.
func (e *Engine) lookup(ctx context.Context, hash engine.InfoHash) (*torrent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.closed {
		return nil, engine.ErrClosed
	}
	t, ok := e.torrents[hash]
	if !ok {
		return nil, fmt.Errorf("%s: %w", hash, engine.ErrNotFound)
	}
	return t, nil
}

// reach is lookup for the methods that need the torrent client: they fail
// while SetAvailable has it down. The caller holds e.mu.
func (e *Engine) reach(ctx context.Context, hash engine.InfoHash) (*torrent, error) {
	t, err := e.lookup(ctx, hash)
	if err == nil && e.down {
		return nil, engine.ErrUnavailable
	}
	return t, err
}

// Available reports what SetAvailable set, true at first; false once the
// engine is closed.
func (e *Engine) Available() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.closed && !e.down
}

// Info returns what SetInfo set; at first the name fake and version v0.0.0.
func (e *Engine) Info() engine.Info {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.info
}

// SetInfo sets what Info returns.
func (e *Engine) SetInfo(info engine.Info) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.info = info
}

// SetAvailable lets a test take the torrent client down and bring it back.
// Meanwhile Get, List and Update work as before, and the methods that need
// the client return engine.ErrUnavailable.
func (e *Engine) SetAvailable(available bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.down = !available
}

// Get returns the status of one torrent.
func (e *Engine) Get(ctx context.Context, hash engine.InfoHash) (engine.Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(ctx, hash)
	if err != nil {
		return engine.Status{}, err
	}
	return t.status, nil
}

// List returns every torrent in the order added.
func (e *Engine) List(ctx context.Context) ([]engine.Status, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, engine.ErrClosed
	}
	list := make([]engine.Status, 0, len(e.order))
	for _, hash := range e.order {
		list = append(list, e.torrents[hash].status)
	}
	return list, nil
}

// Pause puts the torrent in StatePaused and zeroes its rates. A torrent in
// StateError stays in it, with its Error, as in the real engine; Resume
// starts it either way.
func (e *Engine) Pause(ctx context.Context, hash engine.InfoHash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.reach(ctx, hash)
	if err != nil {
		return err
	}
	if t.status.State != engine.StateError {
		t.status.State = engine.StatePaused
	}
	t.paused = true
	t.status.DownloadRate, t.status.UploadRate = 0, 0
	return nil
}

// Resume puts a paused torrent, or one in StateError, back in the state that
// matches its metadata and progress, and clears its error. Other states are
// left alone.
func (e *Engine) Resume(ctx context.Context, hash engine.InfoHash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.reach(ctx, hash)
	if err != nil {
		return err
	}
	if t.status.State == engine.StatePaused || t.status.State == engine.StateError {
		t.status.State, t.status.Error = t.runningState(), ""
	}
	t.paused = false
	return nil
}

// Verify clears the error of a torrent in StateError, which goes back to
// StatePaused if it was paused and otherwise to the state of its metadata
// and progress. The fake has no data to check, so the check ends at once
// and the progress stays: a test that wants the check to find missing data
// lowers BytesCompleted with Update. Verifies counts the calls.
func (e *Engine) Verify(ctx context.Context, hash engine.InfoHash) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.reach(ctx, hash)
	if err != nil {
		return err
	}
	t.verifies++
	if t.status.State != engine.StateError {
		return nil
	}
	t.status.Error = ""
	if t.paused {
		t.status.State = engine.StatePaused
	} else {
		t.status.State = t.runningState()
	}
	return nil
}

// Verifies returns how many times Verify was called for the torrent; 0 for
// an unknown one.
func (e *Engine) Verifies(hash engine.InfoHash) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t, ok := e.torrents[hash]; ok {
		return t.verifies
	}
	return 0
}

// Remove drops the torrent. The fake has no files, so deleteFiles changes
// nothing.
func (e *Engine) Remove(ctx context.Context, hash engine.InfoHash, _ bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := e.reach(ctx, hash); err != nil {
		return err
	}
	delete(e.torrents, hash)
	e.order = slices.DeleteFunc(e.order, func(h engine.InfoHash) bool { return h == hash })
	return nil
}

// MetaInfo returns the .torrent file the torrent was added with or got with
// GotMetadata; nil before that.
func (e *Engine) MetaInfo(ctx context.Context, hash engine.InfoHash) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.reach(ctx, hash)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(t.metainfo), nil
}

// Files returns the files of the torrent's metadata, without padding files;
// an empty list until the metadata is there. The fake downloads in order:
// the bytes of Status.BytesCompleted fill the selected files from the first
// on, and a skipped file keeps what it had when it was skipped.
func (e *Engine) Files(ctx context.Context, hash engine.InfoHash) ([]engine.File, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.reach(ctx, hash)
	if err != nil {
		return nil, err
	}
	list := make([]engine.File, 0, len(t.files))
	done := t.fileDone()
	t.listed(func(i int, f torrentmeta.File) {
		list = append(list, engine.File{
			Path:           strings.Join(f.Path, "/"),
			Size:           f.Length,
			BytesCompleted: done[i],
			Selected:       !t.skipped(i),
		})
	})
	return list, nil
}

// SetFileSelection skips the files at the indexes of skip and selects the
// others. Size becomes the total of the selected files and BytesCompleted
// what is downloaded of them, and a running torrent goes to the state of
// its progress: StateSeeding if the selected files are complete, otherwise
// StateDownloading.
func (e *Engine) SetFileSelection(ctx context.Context, hash engine.InfoHash, skip []int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.reach(ctx, hash)
	if err != nil {
		return err
	}
	if !t.hasMetadata {
		return fmt.Errorf("select the files of %s: %w", hash, engine.ErrMetadataPending)
	}
	if err := t.setSkip(skip); err != nil {
		return err
	}
	if s := t.status.State; s == engine.StateDownloading || s == engine.StateSeeding {
		t.status.State = t.runningState()
	}
	return nil
}

// Skipped returns the indexes of the skipped files of the torrent, in
// order; nil if none is, or for an unknown torrent.
func (e *Engine) Skipped(hash engine.InfoHash) []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, ok := e.torrents[hash]
	if !ok {
		return nil
	}
	var skip []int
	for i, s := range t.skip {
		if s {
			skip = append(skip, i)
		}
	}
	return skip
}

// GotMetadata lets a test deliver the metadata of a magnet link, as a peer
// would: data is a .torrent file with the torrent's info hash (see
// enginetest.Torrent). The torrent takes its name and size, MetaInfo returns
// data, and a torrent in StateMetadata goes on to StateDownloading. The
// AddRequest.SkipFiles of the torrent are skipped, those out of range
// ignored, and the files of a torrent added with AddRequest.Completed are
// checked, as in Add.
func (e *Engine) GotMetadata(hash engine.InfoHash, data []byte) error {
	meta, err := torrentmeta.Parse(data)
	if err != nil {
		return err
	}
	if meta.InfoHash != hash {
		return fmt.Errorf("%w: the .torrent file is of %s, not %s", engine.ErrInvalidInput, meta.InfoHash, hash)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(context.Background(), hash)
	if err != nil {
		return err
	}
	t.hasMetadata = true
	t.metainfo = bytes.Clone(data)
	t.files, t.fullSize = meta.Files, meta.Size
	t.status.Name, t.status.Size = meta.Name, meta.Size
	t.applyPendingSkip()
	if t.status.State == engine.StateMetadata {
		t.status.State = t.runningState()
	}
	if t.completed {
		t.checkFiles()
	}
	return nil
}

// Close empties the engine; every later call fails.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	e.torrents, e.order = nil, nil
	return nil
}

// Update lets a test change a torrent, e.g. to simulate progress, finishing,
// or an error. fn gets a copy of the status; the InfoHash, SavePath and
// AddedAt it sets are ignored. If fn sets a Size, the torrent counts as having
// its metadata from then on, but MetaInfo stays nil: use GotMetadata for a
// magnet whose metainfo matters.
func (e *Engine) Update(hash engine.InfoHash, fn func(*engine.Status)) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, err := e.lookup(context.Background(), hash)
	if err != nil {
		return err
	}
	st := t.status
	fn(&st)
	st.InfoHash, st.SavePath, st.AddedAt = t.status.InfoHash, t.status.SavePath, t.status.AddedAt
	if st.Size > 0 {
		t.hasMetadata = true
	}
	t.status = st
	return nil
}

// SetRateLimits notes the limits, for RateLimits; the fake engine moves no
// data, so they limit nothing.
func (e *Engine) SetRateLimits(ctx context.Context, limits engine.RateLimits) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := limits.Validate(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return engine.ErrClosed
	}
	if e.down {
		return engine.ErrUnavailable
	}
	e.limits = limits
	return nil
}

// RateLimits returns the limits last set by SetRateLimits.
func (e *Engine) RateLimits() engine.RateLimits {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.limits
}
