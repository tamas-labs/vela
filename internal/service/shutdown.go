package service

import (
	"context"
	"errors"
	"time"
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

// abortWait is how long Close waits for the operations and the poll loop
// after it cancelled them. One that has not returned by then is in a call
// that ignores its context, or waits for the lock such a call holds: Close
// leaves it running rather than hold up the shutdown.
const abortWait = 2 * time.Second

// Close shuts the service down. From then on every operation fails with
// ErrShuttingDown, the poll loop stops after its current round, and a check
// of missing files after the torrent it is at. Close waits for the
// operations already running, for that round and for the check until ctx is
// done; then it cancels their contexts and waits at most abortWait more for
// them to return, which they do as soon as the engine or store call they are
// in returns. If some still run after that, it logs a warning and returns
// without them. Once they have all returned, it counts and saves the
// uploaded bytes one last time, within abortWait. Last it releases the
// download root. It closes neither the engine nor the store. Calling Close
// again returns ErrShuttingDown.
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
	close(s.stop)

	if running > 0 {
		s.logger.Info("waiting for running operations", "count", running)
	}
	returned := s.wait(ctx.Done())
	if !returned {
		s.logger.Warn("cancelling the operations still running", "count", s.unfinished(), "err", ctx.Err())
		s.cancelAbort()
		abortCtx, cancel := context.WithTimeout(context.Background(), abortWait)
		defer cancel()
		if returned = s.wait(abortCtx.Done()); !returned {
			s.logger.Warn("operations did not return after cancelling, closing without them",
				"count", s.unfinished(), "waited", abortWait)
		}
	}
	s.cancelAbort()
	if returned {
		// Nothing holds opMu any more. ctx may be done by now.
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortWait)
		defer cancel()
		s.saveLastUploads(saveCtx)
	}
	return s.closeRoot()
}

// wait waits until the running operations, the poll loop and the loop of the
// check of missing files have returned, or until stop is closed. It reports
// whether they returned.
func (s *Service) wait(stop <-chan struct{}) bool {
	for _, ch := range []<-chan struct{}{s.drained, s.done, s.missingDone} {
		// Already returned counts even if stop is closed too.
		select {
		case <-ch:
			continue
		default:
		}
		select {
		case <-ch:
		case <-stop:
			return false
		}
	}
	return true
}

// unfinished is the number of operations still running, the round of the
// poll loop and the check of missing files included.
func (s *Service) unfinished() int {
	s.opsMu.Lock()
	n := s.running
	s.opsMu.Unlock()
	for _, ch := range []<-chan struct{}{s.done, s.missingDone} {
		select {
		case <-ch:
		default:
			n++
		}
	}
	return n
}
