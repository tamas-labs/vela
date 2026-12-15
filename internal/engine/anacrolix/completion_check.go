package anacrolix

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"syscall"
	"time"

	"github.com/anacrolix/torrent/metainfo"
	"go.etcd.io/bbolt"
)

// The on-disk layout of a bolt database (bbolt v1.3, format version 2), as
// far as checkBoltFile needs it. Bolt writes its structures in the byte order
// of the machine; every platform vela runs on (arm64, amd64) is little
// endian.
const (
	boltMagic   = 0xED0CDAED
	boltVersion = 2

	boltPageHeaderSize    = 16 // id u64, flags u16, count u16, overflow u32
	boltElementSize       = 16 // branch: pos, ksize u32, pgid u64; leaf: flags, pos, ksize, vsize u32
	boltBucketHeaderSize  = 16 // root pgid u64, sequence u64
	boltMetaChecksumStart = 56 // the checksum covers the meta up to here

	boltBranchPage   = 0x01
	boltLeafPage     = 0x02
	boltFreelistPage = 0x10
	boltBucketLeaf   = 0x01

	boltNoFreelist = 0xFFFFFFFFFFFFFFFF
	// boltMaxDepth is far deeper than a tree of a few million records gets.
	boltMaxDepth = 64
)

// checkBoltFile reads the pages of the bolt database at path from the file,
// without bolt, and checks that bolt can walk them: the meta page, the
// freelist and every page of the tree are inside the file, have the right
// type and are referenced once. It also checks the records anacrolix reads:
// a bucket per torrent under "completion", keyed by the 20-byte info hash,
// and in it a 4-byte piece index with "c" or "i". Bolt itself trusts the file; on a page
// zeroed by a power cut its cursor loops until the process runs out of
// memory, which no recover can catch, and a damaged freelist can make Open
// allocate gigabytes. Reading with ReadAt rather than through a memory map
// also turns a page past the end of the file into an error, not a fault.
//
// The file is locked like bolt locks it (flock), so that the database of
// another process that holds it is not taken for damaged; that is
// bbolt.ErrTimeout, as from bbolt.Open. A missing or empty file is fine:
// bolt creates the database.
func checkBoltFile(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close() //nolint:errcheck // only read
	if err := lockShared(f, completionLockTimeout); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		// Not for this check to say; bolt fails to open it.
		return nil
	}
	if info.Size() == 0 {
		return nil
	}
	r := boltReader{f: f, size: info.Size()}
	if err := r.check(); err != nil {
		return fmt.Errorf("%w: %s: %w", errDamaged, path, err)
	}
	return nil
}

// lockShared takes a shared flock on f, waiting at most timeout for a
// process that holds an exclusive one. Closing f releases it.
func lockShared(f *os.File, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) //nolint:gosec // a file descriptor fits in an int
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("lock %s: %w", f.Name(), err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("lock %s: %w", f.Name(), bbolt.ErrTimeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// bucketKind says what the records of a bucket must be.
type bucketKind int

const (
	// rootBucket is the top level, which holds the completion bucket.
	rootBucket bucketKind = iota
	// torrentsBucket is the completion bucket: a bucket per torrent.
	torrentsBucket
	// piecesBucket is the bucket of a torrent: its pieces.
	piecesBucket
	// otherBucket is under a key anacrolix does not read: only its pages
	// are checked.
	otherBucket
)

// boltReader reads and checks the pages of one bolt file.
type boltReader struct {
	f        *os.File
	size     int64
	pageSize int64
	// highWater is the meta's page count: every page in use is below it.
	highWater uint64
	// seen is a bit per page, set when the page is reached, against cycles
	// and pages referenced twice.
	seen []uint64
	// bufs holds a page buffer per level of the tree, reused for the
	// pages of the same level: a parent's page is still read while its
	// children are.
	bufs [][]byte
}

func (r *boltReader) mark(id uint64) { r.seen[id/64] |= 1 << (id % 64) }

func (r *boltReader) marked(id uint64) bool { return r.seen[id/64]&(1<<(id%64)) != 0 }

func (r *boltReader) check() error {
	root, freelist, err := r.meta()
	if err != nil {
		return err
	}
	if freelist != boltNoFreelist {
		if err := r.checkFreelist(freelist); err != nil {
			return err
		}
	}
	if root == 0 {
		return errors.New("the root bucket has no page")
	}
	return r.checkTree(root, 0, rootBucket)
}

// meta picks the meta page bolt would use, the valid one with the higher
// transaction id, and returns its root bucket page and freelist page.
func (r *boltReader) meta() (root, freelist uint64, err error) {
	// Bolt takes the page size from the first meta page if it is valid,
	// otherwise it assumes 4096.
	r.pageSize = 4096
	if m, err := r.readMeta(0); err == nil {
		r.pageSize = int64(binary.LittleEndian.Uint32(m[8:]))
	}
	if r.pageSize < 512 || r.pageSize > 1<<16 || r.pageSize&(r.pageSize-1) != 0 {
		return 0, 0, fmt.Errorf("page size %d", r.pageSize)
	}
	if r.size < 2*r.pageSize {
		return 0, 0, fmt.Errorf("the file has %d bytes, less than two pages", r.size)
	}
	var best []byte
	var errs []error
	for i := range int64(2) {
		m, err := r.readMeta(i * r.pageSize)
		if err != nil {
			errs = append(errs, fmt.Errorf("meta page %d: %w", i, err))
			continue
		}
		if best == nil || binary.LittleEndian.Uint64(m[48:]) > binary.LittleEndian.Uint64(best[48:]) {
			best = m
		}
	}
	if best == nil {
		return 0, 0, errors.Join(errs...)
	}
	root = binary.LittleEndian.Uint64(best[16:])
	freelist = binary.LittleEndian.Uint64(best[32:])
	r.highWater = binary.LittleEndian.Uint64(best[40:])
	if r.highWater < 2 || r.highWater > uint64(r.size/r.pageSize) { //nolint:gosec // both positive
		return 0, 0, fmt.Errorf("high water mark of %d pages, the file has %d", r.highWater, r.size/r.pageSize)
	}
	r.seen = make([]uint64, r.highWater/64+1)
	r.mark(0)
	r.mark(1)
	return root, freelist, nil
}

// readMeta reads and validates the meta at offset, as bolt does.
func (r *boltReader) readMeta(offset int64) ([]byte, error) {
	m := make([]byte, boltMetaChecksumStart+8)
	if _, err := r.f.ReadAt(m, offset+boltPageHeaderSize); err != nil {
		return nil, err
	}
	switch {
	case binary.LittleEndian.Uint32(m) != boltMagic:
		return nil, bbolt.ErrInvalid
	case binary.LittleEndian.Uint32(m[4:]) != boltVersion:
		return nil, bbolt.ErrVersionMismatch
	}
	h := fnv.New64a()
	_, _ = h.Write(m[:boltMetaChecksumStart])
	if sum := binary.LittleEndian.Uint64(m[boltMetaChecksumStart:]); sum != 0 && sum != h.Sum64() {
		return nil, bbolt.ErrChecksum
	}
	return m, nil
}

// readPage reads a page with its overflow pages into the buffer of depth
// and checks its header.
func (r *boltReader) readPage(id uint64, depth int) ([]byte, error) {
	if id < 2 || id >= r.highWater {
		return nil, fmt.Errorf("page %d is outside the %d pages in use", id, r.highWater)
	}
	var header [boltPageHeaderSize]byte
	if _, err := r.f.ReadAt(header[:], int64(id)*r.pageSize); err != nil { //nolint:gosec // id is below the high water mark
		return nil, fmt.Errorf("page %d: %w", id, err)
	}
	if got := binary.LittleEndian.Uint64(header[:]); got != id {
		return nil, fmt.Errorf("page %d has the id %d", id, got)
	}
	n := uint64(binary.LittleEndian.Uint32(header[12:])) + 1
	if id+n > r.highWater {
		return nil, fmt.Errorf("page %d has %d overflow pages, past the %d pages in use", id, n-1, r.highWater)
	}
	for i := range n {
		if r.marked(id + i) {
			return nil, fmt.Errorf("page %d is referenced twice", id+i)
		}
		r.mark(id + i)
	}
	for len(r.bufs) <= depth {
		r.bufs = append(r.bufs, nil)
	}
	size := int(n) * int(r.pageSize) //nolint:gosec // bounded by the file size
	if cap(r.bufs[depth]) < size {
		r.bufs[depth] = make([]byte, size)
	}
	p := r.bufs[depth][:size]
	if _, err := r.f.ReadAt(p, int64(id)*r.pageSize); err != nil { //nolint:gosec // see above
		return nil, fmt.Errorf("page %d: %w", id, err)
	}
	return p, nil
}

func (r *boltReader) checkFreelist(id uint64) error {
	p, err := r.readPage(id, 0)
	if err != nil {
		return fmt.Errorf("freelist: %w", err)
	}
	if flags := binary.LittleEndian.Uint16(p[8:]); flags&boltFreelistPage == 0 {
		return fmt.Errorf("freelist page %d has the flags %#x", id, flags)
	}
	start, count := uint64(boltPageHeaderSize), uint64(binary.LittleEndian.Uint16(p[10:]))
	if count == 0xFFFF {
		// The real count is the first element.
		count = binary.LittleEndian.Uint64(p[start:])
		start += 8
	}
	if room := (uint64(len(p)) - start) / 8; count > room {
		return fmt.Errorf("freelist page %d lists %d pages, it has room for %d", id, count, room)
	}
	for i := range count {
		if free := binary.LittleEndian.Uint64(p[start+8*i:]); free < 2 || free >= r.highWater {
			return fmt.Errorf("freelist page %d lists page %d, outside the %d pages in use", id, free, r.highWater)
		}
	}
	return nil
}

// checkTree checks page id of a bucket's tree and everything under it.
func (r *boltReader) checkTree(id uint64, depth int, kind bucketKind) error {
	if depth > boltMaxDepth {
		return fmt.Errorf("page %d is %d levels deep", id, depth)
	}
	p, err := r.readPage(id, depth)
	if err != nil {
		return err
	}
	return r.checkNode(p, fmt.Sprintf("page %d", id), depth, kind)
}

// checkNode checks a branch or leaf page p of a bucket of kind; an inline
// bucket has the same form.
func (r *boltReader) checkNode(p []byte, name string, depth int, kind bucketKind) error {
	if len(p) < boltPageHeaderSize {
		return fmt.Errorf("%s is %d bytes", name, len(p))
	}
	flags := binary.LittleEndian.Uint16(p[8:])
	count := int(binary.LittleEndian.Uint16(p[10:]))
	if boltPageHeaderSize+count*boltElementSize > len(p) {
		return fmt.Errorf("%s has %d elements, too many for its %d bytes", name, count, len(p))
	}
	element := func(i int) []byte { return p[boltPageHeaderSize+i*boltElementSize:] }
	// span returns the n bytes at pos from the start of element i, if they
	// are in the page. Positions are uint32, so the sums fit in an int.
	span := func(i int, pos, n uint32) ([]byte, error) {
		start := boltPageHeaderSize + i*boltElementSize + int(pos)
		if start+int(n) > len(p) {
			return nil, fmt.Errorf("%s: element %d points past the page", name, i)
		}
		return p[start : start+int(n)], nil
	}

	switch flags {
	case boltBranchPage:
		if count == 0 {
			return fmt.Errorf("%s is a branch without elements", name)
		}
		for i := range count {
			e := element(i)
			if _, err := span(i, binary.LittleEndian.Uint32(e), binary.LittleEndian.Uint32(e[4:])); err != nil {
				return err
			}
			if err := r.checkTree(binary.LittleEndian.Uint64(e[8:]), depth+1, kind); err != nil {
				return err
			}
		}
		return nil
	case boltLeafPage:
		for i := range count {
			e := element(i)
			pos := binary.LittleEndian.Uint32(e[4:])
			ksize, vsize := binary.LittleEndian.Uint32(e[8:]), binary.LittleEndian.Uint32(e[12:])
			if pos+ksize < pos {
				return fmt.Errorf("%s: element %d points past the page", name, i)
			}
			key, err := span(i, pos, ksize)
			if err != nil {
				return err
			}
			value, err := span(i, pos+ksize, vsize)
			if err != nil {
				return err
			}
			isBucket := binary.LittleEndian.Uint32(e)&boltBucketLeaf != 0
			child, err := checkRecord(kind, key, value, isBucket)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if !isBucket {
				continue
			}
			if len(value) < boltBucketHeaderSize {
				return fmt.Errorf("%s: bucket %d has a value of %d bytes", name, i, len(value))
			}
			if root := binary.LittleEndian.Uint64(value); root != 0 {
				err = r.checkTree(root, depth+1, child)
			} else {
				err = r.checkNode(value[boltBucketHeaderSize:], name+" inline bucket", depth+1, child)
			}
			if err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("%s has the flags %#x, neither a branch nor a leaf", name, flags)
	}
}

// checkRecord checks a record of a bucket of kind, and for a bucket returns
// the kind of its records.
func checkRecord(kind bucketKind, key, value []byte, isBucket bool) (bucketKind, error) {
	switch kind {
	case rootBucket:
		if string(key) != completionBucket {
			return otherBucket, nil
		}
		if !isBucket {
			return 0, fmt.Errorf("%q is not a bucket", completionBucket)
		}
		return torrentsBucket, nil
	case torrentsBucket:
		if !isBucket || len(key) != len(metainfo.Hash{}) {
			return 0, fmt.Errorf("unexpected record %x in the completion bucket", key)
		}
		return piecesBucket, nil
	case piecesBucket:
		if isBucket || len(key) != 4 || (string(value) != valueComplete && string(value) != valueIncomplete) {
			return 0, fmt.Errorf("unexpected piece record %x = %q", key, value)
		}
		return 0, nil
	default:
		return otherBucket, nil
	}
}
