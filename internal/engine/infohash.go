package engine

import (
	"encoding/hex"
	"fmt"
)

// InfoHash identifies a torrent: the 20-byte SHA-1 hash of its info
// dictionary (BitTorrent v1).
type InfoHash [20]byte

// ParseInfoHash parses the 40-digit hexadecimal form of an info hash, in
// either case. The error matches ErrInvalidInput.
func ParseInfoHash(s string) (InfoHash, error) {
	var h InfoHash
	if len(s) != 2*len(h) {
		return InfoHash{}, fmt.Errorf("%w: info hash %q is not 40 hexadecimal digits", ErrInvalidInput, s)
	}
	if _, err := hex.Decode(h[:], []byte(s)); err != nil {
		return InfoHash{}, fmt.Errorf("%w: info hash %q is not 40 hexadecimal digits", ErrInvalidInput, s)
	}
	return h, nil
}

// String returns the info hash as 40 lowercase hexadecimal digits.
func (h InfoHash) String() string {
	return hex.EncodeToString(h[:])
}

// IsZero reports whether h is the zero value.
func (h InfoHash) IsZero() bool {
	return h == InfoHash{}
}

// MarshalText encodes the info hash like String, so it appears as a string
// in JSON.
func (h InfoHash) MarshalText() ([]byte, error) {
	return []byte(h.String()), nil
}

// UnmarshalText decodes the hexadecimal form, like ParseInfoHash.
func (h *InfoHash) UnmarshalText(text []byte) error {
	parsed, err := ParseInfoHash(string(text))
	if err != nil {
		return err
	}
	*h = parsed
	return nil
}
