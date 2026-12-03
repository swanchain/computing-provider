package computing

import (
	"errors"
	"testing"
)

func healthOf(h *ModelHealthChecker, id string) ModelHealth {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.statuses[id].Health
}

// An unhealthy model used to return to service on one passing probe, so a
// backend that answered now and then between failures flapped in and out of
// registration. It now needs HealthyThreshold passes in a row, and stays
// unroutable while it gets them.
func TestUnhealthyModelNeedsConsecutiveSuccessesToRecover(t *testing.T) {
	cfg := DefaultHealthCheckConfig()
	cfg.UnhealthyThreshold, cfg.HealthyThreshold = 3, 2
	h := NewModelHealthChecker(cfg)
	down := errors.New("connection refused")

	for i := 0; i < 3; i++ {
		h.applyProbeResult("m", "http://x", down)
	}
	if got := healthOf(h, "m"); got != ModelHealthUnhealthy {
		t.Fatalf("after 3 failures: %v, want unhealthy", got)
	}

	h.applyProbeResult("m", "http://x", nil)
	if got := healthOf(h, "m"); got != ModelHealthUnhealthy || h.IsModelHealthy("m") {
		t.Fatalf("after 1 success: %v (routable=%v), want still unhealthy", got, h.IsModelHealthy("m"))
	}

	// A failure part-way through recovery starts the count again.
	h.applyProbeResult("m", "http://x", down)
	h.applyProbeResult("m", "http://x", nil)
	if got := healthOf(h, "m"); got != ModelHealthUnhealthy {
		t.Fatalf("success after a reset: %v, want still unhealthy", got)
	}

	h.applyProbeResult("m", "http://x", nil)
	if got := healthOf(h, "m"); got != ModelHealthHealthy || !h.IsModelHealthy("m") {
		t.Fatalf("after 2 successes in a row: %v, want healthy", got)
	}
}

// A model that was never unhealthy — just configured, or degraded below the
// failure threshold — must not wait for extra probes.
func TestFirstSuccessStillReadiesANewOrDegradedModel(t *testing.T) {
	cfg := DefaultHealthCheckConfig()
	cfg.UnhealthyThreshold, cfg.HealthyThreshold = 3, 2
	h := NewModelHealthChecker(cfg)

	h.applyProbeResult("new", "http://x", nil)
	if got := healthOf(h, "new"); got != ModelHealthHealthy {
		t.Fatalf("new model after first success: %v, want healthy", got)
	}

	h.applyProbeResult("new", "http://x", errors.New("timeout"))
	if got := healthOf(h, "new"); got != ModelHealthDegraded {
		t.Fatalf("after one failure: %v, want degraded", got)
	}
	h.applyProbeResult("new", "http://x", nil)
	if got := healthOf(h, "new"); got != ModelHealthHealthy {
		t.Fatalf("degraded model after one success: %v, want healthy", got)
	}
}
