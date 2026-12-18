package qbittorrent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tamas-labs/vela/internal/engine/qbittorrent/qbt"
)

var _ altSpeedClient = (*qbt.Client)(nil)

// altSpeedFake is a qBittorrent with alternative speed limits that are on
// or off.
type altSpeedFake struct {
	on      bool
	toggles int
	readErr error
	setErr  error
}

func (f *altSpeedFake) AltSpeedMode(context.Context) (bool, error) {
	return f.on, f.readErr
}

func (f *altSpeedFake) ToggleAltSpeedMode(context.Context) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.toggles++
	f.on = !f.on
	return nil
}

func TestDisableAltSpeedMode(t *testing.T) {
	for _, on := range []bool{true, false} {
		f := &altSpeedFake{on: on}
		logger, buf := testLogger()
		if err := disableAltSpeedMode(t.Context(), f, logger); err != nil {
			t.Fatalf("on %v: error = %v", on, err)
		}
		if f.on {
			t.Errorf("on %v: the alternative speed mode is still on", on)
		}
		wantToggles := 0
		if on {
			wantToggles = 1
		}
		if f.toggles != wantToggles {
			t.Errorf("on %v: %d toggles, want %d", on, f.toggles, wantToggles)
		}
		if logged := strings.Contains(buf.String(), "turning off"); logged != on {
			t.Errorf("on %v: log %q, want the change logged only if there was one", on, buf.String())
		}
	}
}

func TestDisableAltSpeedModeErrors(t *testing.T) {
	boom := errors.New("boom")
	for name, f := range map[string]*altSpeedFake{
		"read":   {on: true, readErr: boom},
		"toggle": {on: true, setErr: boom},
	} {
		logger, _ := testLogger()
		if err := disableAltSpeedMode(t.Context(), f, logger); !errors.Is(err, boom) {
			t.Errorf("%s: error = %v, want %v", name, err, boom)
		}
	}
}
