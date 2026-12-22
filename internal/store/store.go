package store

import (
	"context"
	"errors"
	"time"

	"github.com/tamas-labs/vela/internal/engine"
)

// Errors returned by Store methods, possibly wrapped; test them with
// errors.Is.
var (
	// ErrNotFound means the store has no torrent with the given info hash,
	// no setting with the given key, or no watched file with the given path.
	ErrNotFound = errors.New("not found")
	// ErrAlreadyExists means a torrent with the same info hash is already
	// stored.
	ErrAlreadyExists = errors.New("already exists")
	// ErrInvalid means the torrent to store is incomplete: it has no info
	// hash, no time it was added, or neither a magnet link nor metainfo; or
	// that a watched file has no path or no time it was processed.
	ErrInvalid = errors.New("invalid torrent")
)

// Torrent is what the store keeps of a torrent: what the user asked for,
// not how far the download got. The engine's piece completion knows that.
type Torrent struct {
	// InfoHash identifies the torrent.
	InfoHash engine.InfoHash
	// Name is the torrent's name; it may be empty until the metadata of a
	// magnet link arrives.
	Name string
	// Magnet is the magnet link the torrent was added with; empty if it was
	// added from a .torrent file.
	Magnet string
	// MetaInfo is the content of the .torrent file: given when the torrent
	// was added from one, or saved when the metadata of a magnet link
	// arrived. Nil until then, and nil in the result of ListTorrents.
	MetaInfo []byte
	// HasMetaInfo reports whether the store holds the metainfo, also where
	// MetaInfo is left out.
	HasMetaInfo bool
	// SavePath is the save directory relative to the download root,
	// slash-separated; "" is the root itself.
	SavePath string
	// Paused is set when the user paused the torrent.
	Paused bool
	// QueuePos is the torrent's place in the order of the torrents, from 1:
	// the download queue starts the lowest first. CreateTorrent assigns it,
	// MoveTorrent changes it. A removal leaves a gap, which the next move
	// closes.
	QueuePos int64
	// AddedAt is when the torrent was added, in UTC.
	AddedAt time.Time
	// CompletedAt is when the download completed, in UTC; zero until then.
	CompletedAt time.Time
	// LastError is the last error of the torrent; empty if there was none.
	LastError string
	// Removing is set when the user removed the torrent but the removal has
	// not finished: the daemon stopped before the row was deleted, or the
	// delete failed. Such a torrent is not put back in the engine; its
	// removal is finished instead.
	Removing bool
	// DeleteFiles is set with Removing when the torrent's files are deleted
	// too.
	DeleteFiles bool
	// UploadedBytes is how much of the torrent was uploaded, over every run
	// of the daemon, as last saved by SetUploaded.
	UploadedBytes int64
	// PauseReason is why the service paused the torrent on its own, e.g.
	// a seed limit; empty if it did not. The pause of the user is Paused.
	PauseReason string
	// SeedLimitExempt is set when the seed limits skip the torrent.
	SeedLimitExempt bool
	// SkipFiles are the files of the torrent that are not downloaded, by
	// their index in engine.Engine.Files, in ascending order; nil if every
	// file is selected.
	SkipFiles []int
}

// Store keeps the daemon's own state: the torrents and the settings.
// Implementations are safe for concurrent use. Every method that takes an
// info hash returns an error matching ErrNotFound when no torrent has it.
type Store interface {
	// CreateTorrent stores a new torrent at the end of the order: its
	// QueuePos is one more than the largest so far. Of t it takes InfoHash,
	// Name, Magnet, MetaInfo, SavePath, Paused, AddedAt and LastError, and
	// it returns the stored torrent. A new torrent is never Removing, has
	// uploaded nothing, has no PauseReason, is not SeedLimitExempt and has
	// every file selected.
	//
	// It returns ErrInvalid if t has no info hash, no AddedAt, or neither a
	// magnet link nor metainfo, and ErrAlreadyExists if a torrent with the
	// same info hash is stored.
	CreateTorrent(ctx context.Context, t Torrent) (Torrent, error)

	// GetTorrent returns one torrent, with its metainfo.
	GetTorrent(ctx context.Context, hash engine.InfoHash) (Torrent, error)

	// ListTorrents returns every torrent in the order of QueuePos, without
	// their metainfo (see HasMetaInfo): a .torrent file can be large, and
	// GetTorrent reads them one at a time.
	ListTorrents(ctx context.Context) ([]Torrent, error)

	// SetPaused records whether the user paused the torrent.
	SetPaused(ctx context.Context, hash engine.InfoHash, paused bool) error

	// SetMetainfo saves the metainfo of a torrent, with its name from the
	// metadata. It returns ErrInvalid if metainfo is empty.
	SetMetainfo(ctx context.Context, hash engine.InfoHash, name string, metainfo []byte) error

	// SetCompleted records when the download completed; a zero time clears
	// it.
	SetCompleted(ctx context.Context, hash engine.InfoHash, at time.Time) error

	// SetError records the last error of the torrent; "" clears it.
	SetError(ctx context.Context, hash engine.InfoHash, msg string) error

	// SetRemoving records that the user removed the torrent, and whether its
	// files are deleted too, before the torrent leaves the engine; removing
	// false clears both.
	SetRemoving(ctx context.Context, hash engine.InfoHash, removing, deleteFiles bool) error

	// SetUploaded records how much of each torrent of uploaded was
	// uploaded, in one transaction: either all of them are saved or none
	// is. A torrent not stored is skipped, not an error.
	SetUploaded(ctx context.Context, uploaded map[engine.InfoHash]int64) error

	// SetPauseReason records why the service paused the torrent on its own
	// ("" clears it), and whether the seed limits skip it.
	SetPauseReason(ctx context.Context, hash engine.InfoHash, reason string, seedLimitExempt bool) error

	// SetSkipFiles records the files of the torrent that are not
	// downloaded; nil or empty selects every file. The indexes are stored
	// in ascending order, each once; a negative one is ErrInvalid.
	SetSkipFiles(ctx context.Context, hash engine.InfoHash, skip []int) error

	// MoveTorrent puts the torrent at place pos of the order, in one
	// transaction: the torrents from pos on move one place down, and every
	// torrent is numbered again from 1, without gaps. A pos past the last
	// place puts the torrent last. It returns the torrents in their new
	// order, the first at place 1, and ErrInvalid if pos is less than 1.
	MoveTorrent(ctx context.Context, hash engine.InfoHash, pos int64) ([]engine.InfoHash, error)

	// DeleteTorrent removes the torrent from the store.
	DeleteTorrent(ctx context.Context, hash engine.InfoHash) error

	// GetSetting returns the value of a setting, or ErrNotFound if it was
	// never set.
	GetSetting(ctx context.Context, key string) (string, error)

	// SetSetting sets the value of a setting, replacing the earlier one.
	SetSetting(ctx context.Context, key, value string) error

	// SetSettings sets the values of several settings, replacing the earlier
	// ones, in one transaction: either all of them are saved or none is.
	SetSettings(ctx context.Context, values map[string]string) error
}

// WatchFile is what the store keeps of a .torrent file the watch folder
// processed.
type WatchFile struct {
	// Path is the file relative to the download root, slash-separated.
	Path string
	// Size and ModTime are those of the file when it was processed; a file
	// is processed again only if either changes.
	Size    int64
	ModTime time.Time
	// InfoHash is the torrent of the file; zero if the file is not a valid
	// .torrent file.
	InfoHash engine.InfoHash
	// Result is what processing the file did, e.g. added.
	Result string
	// ProcessedAt is when the file was processed, in UTC.
	ProcessedAt time.Time
}

// WatchFiles keeps the files the watch folder processed. Implementations are
// safe for concurrent use.
type WatchFiles interface {
	// GetWatchFile returns the file at path, or ErrNotFound if it was
	// never processed.
	GetWatchFile(ctx context.Context, path string) (WatchFile, error)

	// PutWatchFile stores f, replacing the one at the same path. It returns
	// ErrInvalid if f has no Path or no ProcessedAt.
	PutWatchFile(ctx context.Context, f WatchFile) error

	// WatchFilePaths returns up to limit paths of the stored files, in
	// ascending byte order, those after after only: the next page starts
	// after the last path of the previous one.
	WatchFilePaths(ctx context.Context, after string, limit int) ([]string, error)

	// DeleteWatchFile removes the file at path; a path not stored is not an
	// error.
	DeleteWatchFile(ctx context.Context, path string) error
}
