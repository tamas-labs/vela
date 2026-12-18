package qbittorrent

import (
	"context"
	"fmt"
	"log/slog"
)

// altSpeedClient is the part of the qbt client that disableAltSpeedMode
// uses.
type altSpeedClient interface {
	AltSpeedMode(ctx context.Context) (bool, error)
	ToggleAltSpeedMode(ctx context.Context) error
}

// disableAltSpeedMode turns qBittorrent's alternative speed limits off if
// they are on, e.g. switched on by hand in the WebUI: the limits by the time
// of day are vela's, which sets the global limits itself. With the enforced
// scheduler_enabled false, nothing turns them on again. It runs at startup,
// after enforcePreferences.
func disableAltSpeedMode(ctx context.Context, c altSpeedClient, logger *slog.Logger) error {
	on, err := c.AltSpeedMode(ctx)
	if err != nil {
		return fmt.Errorf("read the qbittorrent alternative speed mode: %w", err)
	}
	if !on {
		return nil
	}
	logger.Info("turning off the qbittorrent alternative speed limits", "why", "the limits by the time of day are vela's")
	if err := c.ToggleAltSpeedMode(ctx); err != nil {
		return fmt.Errorf("turn off the qbittorrent alternative speed mode: %w", err)
	}
	return nil
}
