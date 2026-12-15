package anacrolix

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"go.etcd.io/bbolt"
)

const (
	// completionFileName is the piece completion database in DataDir. The
	// name and the layout are those of the anacrolix bolt database, so the
	// database of an earlier version is read as it is.
	completionFileName = ".torrent.bolt.db"
	// damagedSuffix is added to the name of a database that cannot be read,
	// when it is set aside. Only the last one is kept.
	damagedSuffix = ".damaged"

	completionBucket = "completion"
	valueComplete    = "c"
	valueIncomplete  = "i"

	// completionLockTimeout is how long Open waits for another process that
	// holds the database.
	completionLockTimeout = time.Second
)

// errDamaged marks a piece completion database that cannot be read.
var errDamaged = errors.New("piece completion database is damaged")

// pieceCompletion records which pieces of which torrents are complete, in a
// bolt database that is synced to disk on every commit. The anacrolix bolt
// database does not sync (NoSync), so after a power cut it may be lost or
// unreadable; this one is not, as far as the disk keeps what it synced.
//
// Changes are kept in memory first, as in the anacrolix buffered completion:
// the file storage calls Checkpoint about once a second, after it has
// flushed the data of the pieces completed since the last checkpoint, so a
// piece is never saved as complete before its data is on the disk. Changes
// that make a piece incomplete or unknown are saved with the next
// checkpoint of any torrent, as they cannot claim data that is not there.
type pieceCompletion struct {
	db *bbolt.DB

	// persistMu serializes the writes, so that DeleteTorrent cannot be
	// undone by a checkpoint that read the pending changes before it. It is
	// acquired before mu.
	persistMu sync.Mutex
	mu        sync.RWMutex
	pending   map[metainfo.PieceKey]g.Option[bool]
}

var _ interface {
	storage.PieceCompletion
	storage.PieceCompletionCheckpointer
	storage.PieceCompletionPersistenter
	storage.PieceCompletionTorrentDeleter
} = (*pieceCompletion)(nil)

// openCompletion opens the piece completion database in dir, creating both
// if they are not there. A database that cannot be read, e.g. after a power cut
// under an earlier version, is renamed with damagedSuffix, a warning is
// logged and an empty one is opened: the pieces of every torrent are then
// hashed again, and only the missing ones are downloaded. A database held by
// another process, or one that cannot be opened at all, is an error.
func openCompletion(dir string, logger *slog.Logger) (*pieceCompletion, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, completionFileName)
	db, err := openChecked(path)
	if errors.Is(err, errDamaged) {
		aside := path + damagedSuffix
		if rerr := os.Rename(path, aside); rerr != nil {
			return nil, errors.Join(err, fmt.Errorf("set the damaged database aside: %w", rerr))
		}
		logger.Warn("piece completion database is damaged, set it aside; the pieces of every torrent are checked again",
			"file", path, "moved_to", aside, "err", err)
		db, err = openBolt(path)
	}
	if err != nil {
		return nil, err
	}
	return &pieceCompletion{db: db}, nil
}

// openChecked opens the bolt database at path once checkBoltFile has found
// it sound.
func openChecked(path string) (*bbolt.DB, error) {
	if err := checkBoltFile(path); err != nil {
		return nil, err
	}
	return openBolt(path)
}

// openBolt opens the bolt database at path with sync on. Errors that come
// from the content of the file are marked with errDamaged; so is a panic or
// a memory fault while bolt reads it, should checkBoltFile miss something.
func openBolt(path string) (db *bbolt.DB, err error) {
	defer recoverDamage(&err)
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	db, err = bbolt.Open(path, 0o600, &bbolt.Options{Timeout: completionLockTimeout})
	if err != nil {
		if damagedOnOpen(err) {
			return nil, fmt.Errorf("%w: %s: %w", errDamaged, path, err)
		}
		// The error of opening the file names it already.
		return nil, err
	}
	if db.NoSync {
		// Only to make sure: sync is what this database is for.
		return nil, errors.Join(errors.New("bolt database opened without sync"), db.Close())
	}
	return db, nil
}

// damagedOnOpen reports whether err from bbolt.Open says that the content
// of the file is wrong, rather than that it could not be opened or locked.
func damagedOnOpen(err error) bool {
	return errors.Is(err, bbolt.ErrInvalid) ||
		errors.Is(err, bbolt.ErrVersionMismatch) ||
		errors.Is(err, bbolt.ErrChecksum) ||
		err.Error() == "file size too small"
}

// recoverDamage turns a panic of the calling function into an errDamaged
// error: bolt panics on a page it cannot make sense of. A memory fault, e.g.
// reading a mapped page past the end of a truncated file, is a panic too if
// the caller has turned on debug.SetPanicOnFault. It must be deferred
// directly.
func recoverDamage(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("%w: %v", errDamaged, r)
	}
}

// Persistent tells the file storage that the completion outlives the
// process.
func (c *pieceCompletion) Persistent() bool { return true }

// Get returns the completion of a piece: the pending change if there is one,
// otherwise what the database says.
func (c *pieceCompletion) Get(key metainfo.PieceKey) (storage.Completion, error) {
	c.mu.RLock()
	value, ok := c.pending[key]
	c.mu.RUnlock()
	if ok {
		return storage.Completion{Complete: value.Value, Ok: value.Ok}, nil
	}

	var cn storage.Completion
	err := c.db.View(func(tx *bbolt.Tx) error {
		pieces := torrentBucket(tx, key.InfoHash)
		if pieces == nil {
			return nil
		}
		k := pieceIndexKey(key.Index)
		switch string(pieces.Get(k[:])) {
		case valueComplete:
			cn.Ok, cn.Complete = true, true
		case valueIncomplete:
			cn.Ok = true
		}
		return nil
	})
	if err != nil {
		return storage.Completion{}, fmt.Errorf("get the completion of piece %d of %s: %w", key.Index, key.InfoHash, err)
	}
	return cn, nil
}

// Set records the completion of a piece in memory; Checkpoint or Close saves
// it.
func (c *pieceCompletion) Set(key metainfo.PieceKey, complete g.Option[bool]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = make(map[metainfo.PieceKey]g.Option[bool])
	}
	c.pending[key] = complete
	return nil
}

// completionChange is a pending change to save.
type completionChange struct {
	key   metainfo.PieceKey
	value g.Option[bool]
}

// Checkpoint saves, in one synced transaction, the pending completion of
// keys, whose data the file storage has flushed, and every pending change
// that makes a piece incomplete or unknown.
func (c *pieceCompletion) Checkpoint(keys []metainfo.PieceKey) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	c.mu.RLock()
	var changes []completionChange
	for _, key := range keys {
		if value, ok := c.pending[key]; ok && isComplete(value) {
			changes = append(changes, completionChange{key, value})
		}
	}
	for key, value := range c.pending {
		if !isComplete(value) {
			changes = append(changes, completionChange{key, value})
		}
	}
	c.mu.RUnlock()

	if err := c.write(changes); err != nil {
		return err
	}
	c.mu.Lock()
	for _, change := range changes {
		// A change set since it was read stays pending.
		if current, ok := c.pending[change.key]; ok && current == change.value {
			delete(c.pending, change.key)
		}
	}
	c.mu.Unlock()
	return nil
}

func isComplete(value g.Option[bool]) bool {
	return value.Ok && value.Value
}

// DeleteTorrent forgets every piece of a torrent, pending or saved.
func (c *pieceCompletion) DeleteTorrent(hash metainfo.Hash) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	c.mu.Lock()
	for key := range c.pending {
		if key.InfoHash == hash {
			delete(c.pending, key)
		}
	}
	c.mu.Unlock()

	err := c.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte(completionBucket))
		if root == nil {
			return nil
		}
		if err := root.DeleteBucket(hash[:]); err != nil && !errors.Is(err, bbolt.ErrBucketNotFound) {
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("forget the pieces of %s: %w", hash, err)
	}
	return nil
}

// Close saves every pending change and closes the database. The file
// storage has checkpointed every torrent by then, as closing a torrent
// flushes its data and checkpoints it.
func (c *pieceCompletion) Close() error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()

	c.mu.Lock()
	changes := make([]completionChange, 0, len(c.pending))
	for key, value := range c.pending {
		changes = append(changes, completionChange{key, value})
	}
	c.pending = nil
	c.mu.Unlock()

	return errors.Join(c.write(changes), c.db.Close())
}

// write saves changes in one transaction, which bolt syncs before it
// returns.
func (c *pieceCompletion) write(changes []completionChange) error {
	if len(changes) == 0 {
		return nil
	}
	err := c.db.Update(func(tx *bbolt.Tx) error {
		root, err := tx.CreateBucketIfNotExists([]byte(completionBucket))
		if err != nil {
			return err
		}
		for _, change := range changes {
			k := pieceIndexKey(change.key.Index)
			if !change.value.Ok {
				// Unknown: forget what is saved.
				if pieces := root.Bucket(change.key.InfoHash[:]); pieces != nil {
					if err := pieces.Delete(k[:]); err != nil {
						return err
					}
				}
				continue
			}
			pieces, err := root.CreateBucketIfNotExists(change.key.InfoHash[:])
			if err != nil {
				return err
			}
			value := valueIncomplete
			if change.value.Value {
				value = valueComplete
			}
			if err := pieces.Put(k[:], []byte(value)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("save the completion of %d pieces: %w", len(changes), err)
	}
	return nil
}

// torrentBucket returns the bucket of a torrent's pieces, or nil.
func torrentBucket(tx *bbolt.Tx, hash metainfo.Hash) *bbolt.Bucket {
	root := tx.Bucket([]byte(completionBucket))
	if root == nil {
		return nil
	}
	return root.Bucket(hash[:])
}

// pieceIndexKey is the key of a piece in its torrent's bucket.
func pieceIndexKey(index int) (key [4]byte) {
	binary.BigEndian.PutUint32(key[:], uint32(index)) //nolint:gosec // piece indexes fit in 32 bits, as in the anacrolix layout
	return key
}
