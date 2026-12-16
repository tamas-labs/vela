package service_test

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/tamas-labs/vela/internal/service"
	"github.com/tamas-labs/vela/internal/store"
)

// getSettingStore is a store whose GetSetting fails with err.
type getSettingStore struct {
	store.Store
	err error
}

func (s getSettingStore) GetSetting(context.Context, string) (string, error) {
	return "", s.err
}

func TestAPIKeyGeneratedOnce(t *testing.T) {
	ctx := t.Context()
	st := newStore(t)

	key, created, err := service.APIKey(ctx, st, "")
	if err != nil {
		t.Fatalf("APIKey() error = %v", err)
	}
	if !created {
		t.Error("APIKey() on an empty store: created = false, want true")
	}
	if len(key) != 43 {
		t.Errorf("key %q has %d characters, want 43", key, len(key))
	}
	if b, err := base64.RawURLEncoding.DecodeString(key); err != nil || len(b) != 32 {
		t.Errorf("key %q is not 32 bytes of base64url without padding: %d bytes, %v", key, len(b), err)
	}
	if saved, err := st.GetSetting(ctx, "APIKey"); err != nil || saved != key {
		t.Errorf("stored key = %q, %v, want %q", saved, err, key)
	}

	again, created, err := service.APIKey(ctx, st, "")
	if err != nil || created || again != key {
		t.Errorf("second APIKey() = %q, created %v, %v; want the same key, not created", again, created, err)
	}
}

func TestAPIKeysDiffer(t *testing.T) {
	a, _, err := service.APIKey(t.Context(), newStore(t), "")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := service.APIKey(t.Context(), newStore(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Errorf("two stores got the same key %q", a)
	}
}

func TestAPIKeyFromConfig(t *testing.T) {
	ctx := t.Context()
	st := newStore(t)
	if err := st.SetSetting(ctx, "APIKey", "stored-key-0123456789"); err != nil {
		t.Fatal(err)
	}
	const configured = "configured-key-0123456789"

	// The configured key wins, and the store is not read: a broken store does
	// not matter.
	for name, st := range map[string]store.Store{
		"store has a key": st,
		"store fails":     getSettingStore{Store: st, err: errInjected},
	} {
		key, created, err := service.APIKey(ctx, st, configured)
		if err != nil || created || key != configured {
			t.Errorf("%s: APIKey() = %q, created %v, %v; want the configured key", name, key, created, err)
		}
	}

	if _, err := service.RotateAPIKey(ctx, st, configured); !errors.Is(err, service.ErrAPIKeyFromConfig) {
		t.Errorf("RotateAPIKey() with a configured key: error = %v, want ErrAPIKeyFromConfig", err)
	}
	if saved, _ := st.GetSetting(ctx, "APIKey"); saved != "stored-key-0123456789" {
		t.Errorf("stored key after a refused rotate = %q, want it unchanged", saved)
	}
}

func TestRotateAPIKey(t *testing.T) {
	ctx := t.Context()
	st := newStore(t)
	old, _, err := service.APIKey(ctx, st, "")
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := service.RotateAPIKey(ctx, st, "")
	if err != nil {
		t.Fatalf("RotateAPIKey() error = %v", err)
	}
	if rotated == old || len(rotated) != 43 {
		t.Errorf("RotateAPIKey() = %q, want a new 43-character key (old %q)", rotated, old)
	}
	key, created, err := service.APIKey(ctx, st, "")
	if err != nil || created || key != rotated {
		t.Errorf("APIKey() after rotate = %q, created %v, %v; want the rotated key", key, created, err)
	}

	// A rotate on an empty store makes the first key.
	if _, err := service.RotateAPIKey(ctx, newStore(t), ""); err != nil {
		t.Errorf("RotateAPIKey() on an empty store: %v", err)
	}
}

func TestAPIKeyStoreErrors(t *testing.T) {
	ctx := t.Context()
	if _, _, err := service.APIKey(ctx, getSettingStore{Store: newStore(t), err: errInjected}, ""); !errors.Is(err, errInjected) {
		t.Errorf("APIKey() with a failing GetSetting: error = %v, want errInjected", err)
	}
	failing := failingStore{Store: newStore(t), fail: "SetSetting"}
	if _, _, err := service.APIKey(ctx, failing, ""); !errors.Is(err, errInjected) {
		t.Errorf("APIKey() with a failing SetSetting: error = %v, want errInjected", err)
	}
	if _, err := service.RotateAPIKey(ctx, failing, ""); !errors.Is(err, errInjected) {
		t.Errorf("RotateAPIKey() with a failing SetSetting: error = %v, want errInjected", err)
	}
}
