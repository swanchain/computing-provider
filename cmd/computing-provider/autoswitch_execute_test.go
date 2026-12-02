package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/swanchain/computing-provider-v2/internal/autoswitch"
	"github.com/swanchain/computing-provider-v2/internal/runtime"
)

// recordingDocker fails nothing and records every docker call.
type recordingDocker struct{ calls []string }

func (d *recordingDocker) Run(_ context.Context, args ...string) (string, error) {
	d.calls = append(d.calls, strings.Join(args, " "))
	return "", nil
}

// A plan naming a model with no local weights used to stop the models it was
// replacing first and only then find it could not serve the new one.
func TestExecuteSwitchChecksWeightsBeforeStoppingAnything(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no ~/.swan/models, so no weights for anything
	docker := &recordingDocker{}
	manager := runtime.NewManagerWith(docker, t.TempDir())

	err := executeSwitch(context.Background(), manager, t.TempDir(), &autoswitch.Decision{
		Action: autoswitch.ActionSwitch, Serve: []string{"new/Model"}, Stop: []string{"old/Model"},
	})
	if err == nil || !strings.Contains(err.Error(), "no weights") {
		t.Fatalf("err = %v, want a missing-weights refusal", err)
	}
	var partial *autoswitch.PartialSwitchError
	if errors.As(err, &partial) {
		t.Error("a refusal before any change was reported as a partial switch")
	}
	if len(docker.calls) != 0 {
		t.Errorf("docker was called before the plan was known to be executable: %v", docker.calls)
	}
}
