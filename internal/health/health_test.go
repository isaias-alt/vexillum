package health_test

import (
	"testing"
	"time"

	"github.com/isaias-alt/vexillum/internal/health"
	"github.com/isaias-alt/vexillum/internal/state"
)

func TestHealth_ModelScopedQuotaCooldownAndExpiry(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)

	err := health.RecordFailure(root, &state.TaskFailure{
		Class:   state.FailureQuotaExhausted,
		Summary: "free messages exhausted",
		Harness: "opencode",
		Model:   "opencode/deepseek-v4.1-flash-free",
		ResetAt: now.Add(2 * time.Hour),
	}, now)
	if err != nil {
		t.Fatalf("RecordFailure: %v", err)
	}

	// Same harness+model is in cooldown until ResetAt.
	entry, active, err := health.ActiveCooldown(root, "opencode", "opencode/deepseek-v4.1-flash-free", now.Add(time.Hour))
	if err != nil || !active {
		t.Fatalf("ActiveCooldown = (%+v, %v, %v), want active", entry, active, err)
	}
	if entry.Class != state.FailureQuotaExhausted {
		t.Errorf("Class = %q, want %q", entry.Class, state.FailureQuotaExhausted)
	}
	if !entry.Until.Equal(now.Add(2 * time.Hour)) {
		t.Errorf("Until = %v, want %v", entry.Until, now.Add(2*time.Hour))
	}

	// Another model on the same harness is NOT cooled down by a model-scoped quota failure.
	if _, active, err := health.ActiveCooldown(root, "opencode", "anthropic/claude-sonnet-5", now.Add(time.Hour)); err != nil || active {
		t.Errorf("different model should not be in cooldown, got active=%v err=%v", active, err)
	}

	// After ResetAt, the cooldown expires cleanly.
	if _, active, err := health.ActiveCooldown(root, "opencode", "opencode/deepseek-v4.1-flash-free", now.Add(2*time.Hour)); err != nil || active {
		t.Errorf("expired cooldown should be inactive, got active=%v err=%v", active, err)
	}
}

func TestHealth_AuthAndBillingApplyHarnessWide(t *testing.T) {
	for _, class := range []state.FailureClass{state.FailureAuthFailed, state.FailureUnpaidSubscription} {
		t.Run(string(class), func(t *testing.T) {
			root := t.TempDir()
			now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)

			if err := health.RecordFailure(root, &state.TaskFailure{
				Class:   class,
				Summary: "account error",
				Harness: "claude",
				Model:   "sonnet",
			}, now); err != nil {
				t.Fatalf("RecordFailure: %v", err)
			}

			// Any model on the same harness is cooled down.
			entry, active, err := health.ActiveCooldown(root, "claude", "haiku", now.Add(10*time.Minute))
			if err != nil || !active || entry.Class != class {
				t.Fatalf("ActiveCooldown(claude/haiku) = (%+v, %v, %v), want active %q", entry, active, err, class)
			}

			// A different harness stays healthy.
			if _, active, err := health.ActiveCooldown(root, "agy", "gemini-4-neon-high", now.Add(10*time.Minute)); err != nil || active {
				t.Errorf("different harness should not be in cooldown, got active=%v err=%v", active, err)
			}
		})
	}
}

func TestHealth_ClearRemovesCooldown(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)

	if err := health.RecordFailure(root, &state.TaskFailure{
		Class:   state.FailureAuthFailed,
		Harness: "claude",
		Model:   "sonnet",
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := health.Clear(root, "claude"); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if _, active, err := health.ActiveCooldown(root, "claude", "sonnet", now.Add(time.Minute)); err != nil || active {
		t.Errorf("after Clear, active=%v err=%v, want false/nil", active, err)
	}
}

func TestHealth_CapsDistantResetAt(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)

	if err := health.RecordFailure(root, &state.TaskFailure{
		Class:   state.FailureQuotaExhausted,
		Harness: "claude",
		Model:   "sonnet",
		ResetAt: now.Add(30 * 24 * time.Hour),
	}, now); err != nil {
		t.Fatal(err)
	}
	entry, active, err := health.ActiveCooldown(root, "claude", "sonnet", now.Add(time.Hour))
	if err != nil || !active {
		t.Fatalf("ActiveCooldown = (%+v, %v, %v), want active", entry, active, err)
	}
	if want := now.Add(health.MaxResetCooldown); !entry.Until.Equal(want) {
		t.Errorf("Until = %v, want capped at %v", entry.Until, want)
	}
}
