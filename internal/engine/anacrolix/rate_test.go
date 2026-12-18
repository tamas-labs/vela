package anacrolix

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent/metainfo"

	"github.com/tamas-labs/vela/internal/engine"
)

// The limit of the rate tests and what the 10-second average may reach: the
// acceptance criteria of issue 5.2, with MB read as MiB.
const (
	testRateLimit = 1 << 20
	maxRateFactor = 1.1
	limitWindow   = 10 * time.Second
	// rateWarmUp lets the transfer start and the limiter spend its burst
	// before the window opens.
	rateWarmUp = 2 * time.Second
	// rateTestSize is large enough that the transfer at testRateLimit lasts
	// past the warm-up and the window.
	rateTestSize = 16 << 20
)

// rateTest is a seeder and a leecher of one generated torrent, connected
// over loopback.
type rateTest struct {
	hash            engine.InfoHash
	seeder, leecher *Engine
}

// startRateTest seeds a generated rateTestSize torrent with seederLimits and
// starts downloading it with leecherLimits, both set before the transfer
// starts.
func startRateTest(t *testing.T, seederLimits, leecherLimits engine.RateLimits) *rateTest {
	t.Helper()
	deadline := time.Now().Add(downloadTimeout)
	root := t.TempDir()
	writeRandomFile(t, filepath.Join(root, "big.bin"), rateTestSize, 7)
	info := metainfo.Info{PieceLength: 256 << 10}
	if err := info.BuildFromFilePath(filepath.Join(root, "big.bin")); err != nil {
		t.Fatal(err)
	}
	data := torrentFile(t, info)

	seeder := startEngine(t, testOptions(t))
	if err := seeder.SetRateLimits(t.Context(), seederLimits); err != nil {
		t.Fatalf("seeder SetRateLimits() error = %v", err)
	}
	st, err := seeder.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: root})
	if err != nil {
		t.Fatalf("seeder Add() error = %v", err)
	}
	waitState(t, seeder, st.InfoHash, engine.StateSeeding, deadline)

	leecher := startEngine(t, testOptions(t))
	if err := leecher.SetRateLimits(t.Context(), leecherLimits); err != nil {
		t.Fatalf("leecher SetRateLimits() error = %v", err)
	}
	if _, err := leecher.Add(t.Context(), engine.AddRequest{Torrent: data, SavePath: t.TempDir()}); err != nil {
		t.Fatalf("leecher Add() error = %v", err)
	}
	rt := &rateTest{hash: st.InfoHash, seeder: seeder, leecher: leecher}
	testTorrent{hash: st.InfoHash, addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: seeder.Port()}}.connect(t, leecher)
	return rt
}

// rate returns the bytes per second that moved from the seeder to the
// leecher over d, as the leecher received them (down) and as the seeder sent
// them (up).
func (rt *rateTest) rate(t *testing.T, d time.Duration) (down, up float64) {
	t.Helper()
	before, start := measure(t, rt.hash, rt.leecher, rt.seeder), time.Now()
	time.Sleep(d)
	after, elapsed := measure(t, rt.hash, rt.leecher, rt.seeder), time.Since(start).Seconds()
	return float64(after.down-before.down) / elapsed, float64(after.up-before.up) / elapsed
}

// checkLimited checks a 10-second average against testRateLimit: at most
// maxRateFactor times the limit, and at least half of it, so that a
// transfer that did not run does not pass.
func checkLimited(t *testing.T, what string, got float64) {
	t.Helper()
	const mib = 1 << 20
	t.Logf("%s rate over %v: %.3f MiB/s", what, limitWindow, got/mib)
	if got > maxRateFactor*testRateLimit || got < testRateLimit/2 {
		t.Errorf("%s rate over %v = %.2f MiB/s, want %.2f-%.2f MiB/s",
			what, limitWindow, got/mib, 0.5*testRateLimit/mib, maxRateFactor*testRateLimit/mib)
	}
}

func TestDownloadRateLimit(t *testing.T) {
	t.Parallel()
	rt := startRateTest(t, engine.RateLimits{}, engine.RateLimits{Download: testRateLimit})
	time.Sleep(rateWarmUp)
	down, _ := rt.rate(t, limitWindow)
	checkLimited(t, "download", down)
}

func TestUploadRateLimit(t *testing.T) {
	t.Parallel()
	rt := startRateTest(t, engine.RateLimits{Upload: testRateLimit}, engine.RateLimits{})
	time.Sleep(rateWarmUp)
	_, up := rt.rate(t, limitWindow)
	checkLimited(t, "upload", up)
}

// TestRaiseRateLimit checks that a raised limit takes effect within 2
// seconds, on a running transfer: the rate of the 2 seconds after the raise
// is well above the old limit.
func TestRaiseRateLimit(t *testing.T) {
	t.Parallel()
	const low, high = 256 << 10, 4 << 20
	rt := startRateTest(t, engine.RateLimits{}, engine.RateLimits{Download: low})
	time.Sleep(rateWarmUp)
	before, _ := rt.rate(t, time.Second)
	if before > maxRateFactor*low*1.5 {
		t.Fatalf("rate under the low limit = %.0f B/s, want about %d", before, low)
	}

	if err := rt.leecher.SetRateLimits(t.Context(), engine.RateLimits{Download: high}); err != nil {
		t.Fatalf("SetRateLimits() error = %v", err)
	}
	after, _ := rt.rate(t, 2*time.Second)
	t.Logf("rate under %d B/s: %.0f B/s; in the 2 seconds after raising it to %d B/s: %.0f B/s", low, before, high, after)
	if after < 4*low {
		t.Errorf("rate in the 2 seconds after raising the limit from %d to %d B/s = %.0f B/s, want at least %d",
			low, high, after, 4*low)
	}

	// Lifting the limit (0) lets the rest through at full speed.
	if err := rt.leecher.SetRateLimits(t.Context(), engine.RateLimits{}); err != nil {
		t.Fatalf("SetRateLimits(0) error = %v", err)
	}
	waitState(t, rt.leecher, rt.hash, engine.StateSeeding, time.Now().Add(downloadTimeout))
}
