package anacrolix

import (
	"testing"

	"github.com/tamas-labs/vela/internal/engine"
	"github.com/tamas-labs/vela/internal/engine/enginetest"
)

// TestContract runs the behaviour every engine.Engine shares, with no peers
// and no network.
func TestContract(t *testing.T) {
	enginetest.Run(t, func(t *testing.T) engine.Engine { return newTestEngine(t) })
}
