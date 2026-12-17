package service_test

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

func TestSpace(t *testing.T) {
	svc, _, _ := newService(t)
	sp, err := svc.Space(t.Context())
	if runtime.GOOS != "linux" {
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("Space() on %s error = %v, want ErrUnsupported", runtime.GOOS, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("Space() error = %v", err)
	}
	if sp.Total <= 0 || sp.Free < 0 || sp.Free > sp.Total {
		t.Errorf("Space() = %+v, want 0 <= Free <= Total and Total > 0", sp)
	}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.Space(cancelled); !errors.Is(err, context.Canceled) {
		t.Errorf("Space() with a cancelled context error = %v, want context.Canceled", err)
	}
}
