package service

import (
	"context"
	"errors"
)

// ErrShuttingDown means the service is shutting down: Close has begun, and
// it takes no new operations. Test for it with errors.Is.
var ErrShuttingDown = errors.New("service is shutting down")

// begin registers an operation, so that Close waits for it. It fails with
// ErrShuttingDown once Close has begun. The returned context is ctx, also
// cancelled if Close stops waiting; the operation calls end when it returns.
func (s *Service) begin(ctx context.Context) (opCtx context.Context, end func(), err error) {
	s.opsMu.Lock()
	defer s.opsMu.Unlock()
	if s.closing {
		return nil, nil, ErrShuttingDown
	}
	s.running++
	opCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.abort, cancel)
	return opCtx, func() {
		stop()
		cancel()
		s.opsMu.Lock()
		defer s.opsMu.Unlock()
		s.running--
		if s.closing && s.running == 0 {
			close(s.drained)
		}
	}, nil
}

// Close shuts the service down. From then on every operation fails with
// ErrShuttingDown. Close waits for the operations already running until ctx
// is done; then it cancels their contexts and waits for them to return,
// which they do as soon as the engine or store call they are in returns.
// Last it stops the queue and releases the download root. It closes neither
// the engine nor the store. Calling Close again returns ErrShuttingDown.
func (s *Service) Close(ctx context.Context) error {
	s.opsMu.Lock()
	if s.closing {
		s.opsMu.Unlock()
		return ErrShuttingDown
	}
	s.closing = true
	running := s.running
	if running == 0 {
		close(s.drained)
	}
	s.opsMu.Unlock()

	if running > 0 {
		s.logger.Info("waiting for running operations", "count", running)
		select {
		case <-s.drained:
		case <-ctx.Done():
			s.opsMu.Lock()
			running = s.running
			s.opsMu.Unlock()
			if running > 0 {
				s.logger.Warn("cancelling the operations still running", "count", running, "err", ctx.Err())
			}
			s.cancelAbort()
			<-s.drained
		}
	}
	s.cancelAbort()
	close(s.stop)
	<-s.done
	return s.closeRoot()
}
