package wekaclient

import (
	"context"
	"errors"
	"testing"

	"github.com/weka/go-steps-engine/lifecycle"
)

func TestWaitForCsiBase(t *testing.T) {
	prev := waitForPlatform
	t.Cleanup(func() { waitForPlatform = prev })

	var asked string
	waitForPlatform = func(_ context.Context, component string) bool {
		asked = component
		return true
	}
	if err := waitForCsiBase(context.Background()); err != nil {
		t.Fatalf("ready component must pass, got %v", err)
	}
	if asked != "csi-base" {
		t.Errorf("asked for %q, want csi-base", asked)
	}

	waitForPlatform = func(context.Context, string) bool { return false }
	err := waitForCsiBase(context.Background())
	var waitErr *lifecycle.WaitError
	if !errors.As(err, &waitErr) {
		t.Fatalf("want WaitError, got %v", err)
	}
	if waitErr.Duration <= 0 {
		t.Error("WaitError must carry a requeue duration")
	}
}
