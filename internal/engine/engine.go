package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// Engine is a torrent client. Implementations are safe for concurrent use.
//
// Every method that takes an InfoHash returns an error matching ErrNotFound
// (with errors.Is) when the engine has no torrent with that hash.
type Engine interface {
	// Add adds a torrent and returns its status right away, without waiting
	// for the metadata of a magnet link. The download starts once the
	// metadata is there, unless req.Paused is set.
	//
	// It returns ErrInvalidInput for an invalid request and ErrAlreadyExists
	// when a torrent with the same info hash was already added. An engine
	// that is a Reconciler takes over a torrent its client kept.
	Add(ctx context.Context, req AddRequest) (Status, error)

	// Get returns the status of one torrent.
	Get(ctx context.Context, hash InfoHash) (Status, error)

	// List returns the status of every torrent, in the order they were added
	// to the engine. It does not wait for the network.
	List(ctx context.Context) ([]Status, error)

	// Pause stops downloading and uploading. Pausing a paused torrent is not
	// an error. A torrent in StateError stays in it, with its Error: the
	// error says why it stopped, and only Resume clears it.
	Pause(ctx context.Context, hash InfoHash) error

	// Resume restarts downloading and uploading. It also clears the error
	// of a torrent in StateError, paused or not, so the torrent tries again:
	// one added with AddRequest.Completed whose files are missing downloads
	// them again. Resuming a torrent that is neither paused nor in
	// StateError is not an error and changes nothing.
	Resume(ctx context.Context, hash InfoHash) error

	// Verify checks every piece of the torrent on the disk again, and
	// downloads the missing and damaged ones. It clears the error of a
	// torrent in StateError, as Resume does, but keeps the pause: a paused
	// torrent is checked, and downloads what it lacks after Resume.
	//
	// It returns at once; the check runs in the background, and on a large
	// torrent it can take minutes. Until it ends, the torrent is not in
	// StateSeeding: it is not known to be complete. Remove and Close stop it.
	// A Verify while a check runs has the check start over once it ends.
	// While a magnet link waits for its metadata there is nothing to check
	// yet: Verify only clears the error.
	Verify(ctx context.Context, hash InfoHash) error

	// Remove takes the torrent out of the engine. With deleteFiles it also
	// deletes the torrent's own files and the directories it created that are
	// left empty, but never the SavePath directory itself nor anything
	// outside it.
	Remove(ctx context.Context, hash InfoHash, deleteFiles bool) error

	// MetaInfo returns the torrent's metainfo as the content of a .torrent
	// file, from which Add can restore the torrent without waiting for the
	// metadata. It returns nil, and no error, while a magnet link waits for
	// its metadata.
	MetaInfo(ctx context.Context, hash InfoHash) ([]byte, error)

	// Files returns the files of the torrent, in the order of its metadata,
	// with how much of each is downloaded. It returns an empty list, and no
	// error, while a magnet link waits for its metadata. It does not wait
	// for the network, and keeps nothing of the list after it returns.
	Files(ctx context.Context, hash InfoHash) ([]File, error)

	// SetFileSelection sets which files of the torrent are downloaded: the
	// files at the indexes of skip, in the order of Files, are not, and the
	// others are. A nil or empty skip selects every file. A skipped file
	// keeps what is already downloaded of it, and the pieces it shares
	// with a selected file are still downloaded, so a little of it may get
	// on the disk. Size, BytesCompleted and Progress of the Status count
	// the selected files only, and the torrent is in StateSeeding once they
	// are complete; selecting a file that is not complete takes a seeding
	// torrent back to StateDownloading. It takes effect at once, also on a
	// paused torrent.
	//
	// It returns ErrMetadataPending while a magnet link waits for its
	// metadata, and ErrInvalidInput for an index out of range, or if skip
	// has every file.
	SetFileSelection(ctx context.Context, hash InfoHash, skip []int) error

	// SetRateLimits limits the download and upload rates of all the
	// torrents together; see RateLimits. It can be called at any time, and
	// takes effect at once, on the running transfers too. It returns
	// ErrInvalidInput for a negative limit.
	SetRateLimits(ctx context.Context, limits RateLimits) error

	// Available reports whether the torrent client can be reached. One that
	// runs in this process always can, until Close; one that is a process
	// of its own may be down. The engine then connects to it again on its
	// own. Until it has, Get and List return what the client last reported,
	// so no torrent seems gone or stopped, and the other methods return
	// ErrUnavailable. It does not wait for the network.
	Available() bool

	// Info describes the torrent client. It does not wait for the network,
	// and works after Close too. While a client that is a process of its own
	// is down, it is what the client last reported.
	Info() Info

	// Close stops the engine and releases its resources. After Close every
	// other method that returns an error returns ErrClosed.
	Close() error
}

// Reconciler is an Engine whose torrent client keeps its torrents itself, so
// it still has them when the daemon starts again. Its Add takes over such a
// torrent, with the pause and the file selection of the request and without
// checking its data again; if the client saves it in another directory, the
// torrent goes to StateError.
type Reconciler interface {
	Engine

	// Restored tells the engine that every saved torrent was added. It
	// stops those that the client kept but that were not added, and leaves
	// them and their files there. It returns ErrUnavailable if the torrent
	// client cannot be reached; it can be called again then.
	Restored(ctx context.Context) error
}

// Errors returned by Engine methods, possibly wrapped; test them with
// errors.Is.
var (
	// ErrNotFound means the engine has no torrent with the given info hash.
	ErrNotFound = errors.New("torrent not found")
	// ErrAlreadyExists means a torrent with the same info hash was already added.
	ErrAlreadyExists = errors.New("torrent already exists")
	// ErrInvalidInput means the request is invalid, e.g. a malformed magnet
	// link or .torrent file, or a relative SavePath.
	ErrInvalidInput = errors.New("invalid input")
	// ErrFilesMissing is the reason a torrent added with
	// AddRequest.Completed stops: some of its files are gone from the disk.
	// Status.Error starts with its text.
	ErrFilesMissing = errors.New("files are missing")
	// ErrMetadataPending means the torrent has no metadata yet, so it has
	// no files to select.
	ErrMetadataPending = errors.New("the metadata of the torrent is not there yet")
	// ErrUnavailable means the torrent client cannot be reached now; see
	// Engine.Available. The call can be tried again later.
	ErrUnavailable = errors.New("the torrent client is not available")
	// ErrClosed means the engine was closed.
	ErrClosed = errors.New("torrent engine is closed")
)

// State is the lifecycle state of a torrent.
type State string

// The states of a torrent.
const (
	// StateMetadata: the metadata (the info dictionary) of a magnet link is
	// not there yet.
	StateMetadata State = "metadata"
	// StateQueued: waiting for a free download slot. The engine never reports
	// it; the service sets it for torrents it holds back.
	StateQueued State = "queued"
	// StateDownloading: the metadata is there and data is missing, or Verify
	// is checking the data.
	StateDownloading State = "downloading"
	// StateSeeding: every piece of the selected files is complete; the
	// torrent uploads only.
	StateSeeding State = "seeding"
	// StatePaused: stopped by Pause or added with AddRequest.Paused.
	StatePaused State = "paused"
	// StateError: the torrent stopped because of an error, see Status.Error.
	StateError State = "error"
)

// Info describes the torrent client of an Engine.
type Info struct {
	// Name is the name of the client, as the configuration names the engine.
	Name string
	// Version is the version of the client, e.g. v5.3.2.
	Version string
	// Warning tells why this version of the client should not be used; empty
	// if there is nothing to say.
	Warning string
}

// AddRequest describes a torrent to add. Exactly one of Magnet and Torrent
// must be set.
type AddRequest struct {
	// Magnet is a magnet link (magnet:?xt=urn:btih:...).
	Magnet string
	// Torrent is the content of a .torrent file.
	Torrent []byte
	// SavePath is the absolute directory the torrent's files are saved under.
	SavePath string
	// Paused adds the torrent without starting it.
	Paused bool
	// AddedAt is when the torrent was first added, for a torrent restored
	// after a restart; zero means now. Status.AddedAt reports it.
	AddedAt time.Time
	// Completed says the torrent's download finished before, for a torrent
	// restored after a restart. Once the engine has the metadata, it checks
	// that every selected file (see SkipFiles) is on the disk with its full
	// length. If one is not, the engine downloads nothing until Resume: the
	// torrent goes to StateError, with an Error that starts with the text of
	// ErrFilesMissing.
	Completed bool
	// SkipFiles are the files not to download, for a torrent restored after
	// a restart, as for Engine.SetFileSelection; they are skipped from the
	// start. For a .torrent file an index out of range is ErrInvalidInput;
	// for a magnet link, whose files are not known yet, it is ignored once
	// the metadata is there.
	SkipFiles []int
}

// Validate checks the parts of the request that need no parsing: exactly one
// source and an absolute SavePath. The errors match ErrInvalidInput.
// Implementations still have to reject a malformed magnet link or .torrent
// file.
func (r AddRequest) Validate() error {
	switch {
	case r.Magnet == "" && len(r.Torrent) == 0:
		return fmt.Errorf("%w: neither a magnet link nor a .torrent file is given", ErrInvalidInput)
	case r.Magnet != "" && len(r.Torrent) != 0:
		return fmt.Errorf("%w: both a magnet link and a .torrent file are given", ErrInvalidInput)
	case r.SavePath == "":
		return fmt.Errorf("%w: SavePath is empty", ErrInvalidInput)
	case !filepath.IsAbs(r.SavePath):
		return fmt.Errorf("%w: SavePath %q is not absolute", ErrInvalidInput, r.SavePath)
	}
	return nil
}

// RateLimits are the rate limits of all the torrents together, in bytes per
// second; 0 means no limit.
type RateLimits struct {
	Download int64
	Upload   int64
}

// Validate returns an error matching ErrInvalidInput for a negative limit.
func (l RateLimits) Validate() error {
	switch {
	case l.Download < 0:
		return fmt.Errorf("%w: download rate limit %d is negative", ErrInvalidInput, l.Download)
	case l.Upload < 0:
		return fmt.Errorf("%w: upload rate limit %d is negative", ErrInvalidInput, l.Upload)
	}
	return nil
}

// File is a file of a torrent.
type File struct {
	// Path is where the file is under the torrent's SavePath, with forward
	// slashes: the torrent's name for a single-file torrent, and the
	// torrent's name, its directory, followed by the file's path for a
	// multi-file one.
	Path string
	// Size is the length of the file in bytes.
	Size int64
	// BytesCompleted is the number of bytes of the file downloaded, from 0
	// to Size.
	BytesCompleted int64
	// Selected reports whether the file is downloaded; see
	// Engine.SetFileSelection.
	Selected bool
}

// Status is a snapshot of one torrent.
type Status struct {
	// InfoHash identifies the torrent.
	InfoHash InfoHash
	// Name is the torrent's name: from the metadata, or until then the
	// display name of the magnet link, if any.
	Name string
	// State is the lifecycle state.
	State State
	// Size is the total size of the torrent's files in bytes; 0 until the
	// metadata is there. With files skipped (see Engine.SetFileSelection)
	// it is the total of the selected files.
	Size int64
	// BytesCompleted is the number of bytes downloaded and verified; with
	// files skipped, of the selected files.
	BytesCompleted int64
	// Progress is BytesCompleted / Size, from 0 to 1; 0 while Size is 0.
	Progress float64
	// DownloadRate is the download speed in bytes per second.
	DownloadRate int64
	// UploadRate is the upload speed in bytes per second.
	UploadRate int64
	// BytesUploaded is the number of bytes of the torrent's data the engine
	// has uploaded. While the engine runs it only grows; whether it starts
	// from zero after the engine restarts depends on the engine, so the
	// service counts what it grows by.
	BytesUploaded int64
	// Peers is the number of connected peers.
	Peers int
	// SavePath is the absolute directory the files are saved under.
	SavePath string
	// AddedAt is when the torrent was added: AddRequest.AddedAt, or the time
	// of Add.
	AddedAt time.Time
	// Error describes the error that stopped the torrent; set only in
	// StateError.
	Error string
	// TrackerMessage tells why no tracker of the torrent works, e.g. the
	// text with which its tracker refused it. It does not stop the torrent,
	// so it is not an Error; it is empty while a tracker works, in
	// StatePaused and StateError, and for an engine that does not report it.
	TrackerMessage string
}
