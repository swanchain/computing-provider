package computing

import "testing"

// A model over its own limit must not spend the global budget on the
// requests it refuses: other models would be throttled while within theirs.
func TestModelRefusalLeavesGlobalBudget(t *testing.T) {
	rl := NewRateLimiter(RateLimiterConfig{TokensPerSecond: 0.001, BurstSize: 10}, nil)
	rl.SetModelLimit("limited", 0.001, 1)

	allowed := 0
	for i := 0; i < 10; i++ {
		if rl.AllowModel("limited") {
			allowed++
		}
	}
	if allowed != 1 {
		t.Fatalf("limited model allowed %d times, want 1 (its burst)", allowed)
	}
	if !rl.AllowModel("other") {
		t.Fatal("another model was throttled by requests the limited model refused")
	}
}

// The reverse: a request the global bucket refuses must not use up the
// model's own allowance.
func TestGlobalRefusalLeavesModelBudget(t *testing.T) {
	rl := NewRateLimiter(RateLimiterConfig{TokensPerSecond: 0.001, BurstSize: 1}, nil)
	rl.SetModelLimit("m", 0.001, 1)

	if !rl.AllowModel("other") { // spends the only global token
		t.Fatal("first request refused")
	}
	if rl.AllowModel("m") {
		t.Fatal("allowed with the global bucket empty")
	}
	tokens, _, allowed, _ := rl.modelBuckets["m"].GetStats()
	if tokens < 0.999 || allowed != 0 {
		t.Fatalf("model bucket tokens=%.3f allowed=%d after a global refusal, want 1 and 0", tokens, allowed)
	}
}
