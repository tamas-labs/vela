package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/tamas-labs/vela/internal/store"
)

// settingAPIKey is the store's key of the generated API key.
const settingAPIKey = "APIKey"

// apiKeyBytes is the number of random bytes of a generated API key; base64url
// without padding makes 43 characters of them.
const apiKeyBytes = 32

// ErrAPIKeyFromConfig means the API key is set in the configuration, so it
// cannot be rotated in the store. Test for it with errors.Is.
var ErrAPIKeyFromConfig = errors.New("the API key is set in the configuration")

// APIKey returns the key that the API checks. The configured key wins, if
// not empty, and the store is not read. Otherwise it is the key in the store;
// if the store has none, a new one is generated and saved, and created is
// true. The daemon and the apikey commands share it, so they agree on the
// key.
func APIKey(ctx context.Context, st store.Store, configured string) (key string, created bool, err error) {
	if configured != "" {
		return configured, false, nil
	}
	key, err = st.GetSetting(ctx, settingAPIKey)
	switch {
	case err == nil && key != "":
		return key, false, nil
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return "", false, fmt.Errorf("read the api key: %w", err)
	}
	key, err = saveNewAPIKey(ctx, st)
	if err != nil {
		return "", false, err
	}
	return key, true, nil
}

// RotateAPIKey replaces the key in the store with a new one and returns it.
// It returns ErrAPIKeyFromConfig if configured is not empty: that key is
// changed in the configuration. A running daemon keeps the key it read at
// startup until it is restarted.
func RotateAPIKey(ctx context.Context, st store.Store, configured string) (string, error) {
	if configured != "" {
		return "", ErrAPIKeyFromConfig
	}
	return saveNewAPIKey(ctx, st)
}

// saveNewAPIKey generates a key and saves it in the store.
func saveNewAPIKey(ctx context.Context, st store.Store) (string, error) {
	key := newAPIKey()
	if err := st.SetSetting(ctx, settingAPIKey, key); err != nil {
		return "", fmt.Errorf("save the api key: %w", err)
	}
	return key, nil
}

// newAPIKey returns apiKeyBytes random bytes, base64url without padding.
func newAPIKey() string {
	b := make([]byte, apiKeyBytes)
	// crypto/rand.Read never fails; it crashes the program if the system
	// has no randomness.
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
