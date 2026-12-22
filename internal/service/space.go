package service

import (
	"context"
	"fmt"
)

// Space is the space on the volume of the download root, in bytes.
type Space struct {
	// Free is what the daemon's user may still write.
	Free int64
	// Total is the size of the volume.
	Total int64
}

// Space returns the space on the volume of the download root. Where the
// operating system cannot tell (anything but Linux), it returns an error
// matching errors.ErrUnsupported.
func (s *Service) Space(ctx context.Context) (Space, error) {
	ctx, end, err := s.begin(ctx)
	if err != nil {
		return Space{}, err
	}
	defer end()
	if err := ctx.Err(); err != nil {
		return Space{}, err
	}
	sp, err := s.freeSpace(s.dir)
	if err != nil {
		return Space{}, fmt.Errorf("space of the download root: %w", err)
	}
	return sp, nil
}
