package anacrolix

import (
	"context"

	"golang.org/x/time/rate"

	"github.com/tamas-labs/vela/internal/engine"
)

// downloadBurst is the burst of the download limiter: the most bytes a
// connection reads at once while a limit is set. anacrolix cuts each read
// from a peer to the burst, then reserves what it read (ratelimitreader.go),
// so any burst works, but it must never change: a read cut to the old burst
// and reserved after the burst went down makes anacrolix panic. A small
// burst keeps the rate even, and a limit raised takes effect soon on a
// connection waiting for tokens: it waits at most downloadBurst / the old
// limit, e.g. a quarter of a second at 256 KiB/s.
//
// The upload limiter's burst is MaxAllocPeerRequestDataPerConn, the
// anacrolix default (1 MiB), and never changes either: anacrolix reserves a
// whole peer request at once and panics if it is larger than the burst
// (peerconn.go), and it buffers no request larger than
// MaxAllocPeerRequestDataPerConn, so requests accepted while there was no
// limit fit too.
const downloadBurst = 64 << 10

// SetRateLimits sets the limits of the client's rate limiters, which every
// connection shares; 0 lifts a limit. Only the limits change, see
// downloadBurst. A connection waiting for tokens under the old limit may
// finish that wait before the new one applies to it.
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
	e.down.SetLimit(rateLimit(limits.Download))
	e.up.SetLimit(rateLimit(limits.Upload))
	e.logger.Debug("rate limits set", "download", limits.Download, "upload", limits.Upload)
	return nil
}

// rateLimit returns the limit of a limiter for n bytes per second, 0 being
// no limit.
func rateLimit(n int64) rate.Limit {
	if n == 0 {
		return rate.Inf
	}
	return rate.Limit(n)
}
