package sentinel_test

import (
	"strings"
	"testing"

	"github.com/isaias-alt/vexillum/internal/sentinel"
	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

func TestTick_OpenCodeQuotaScreenMarkedBlockedSettlesAsFailedQuota(t *testing.T) {
	home := t.TempDir()
	root := projectRoot(home, "proj-oc-quota")

	task := newRunningTask(t, root, "vx-oc-scout")
	task.Kind = state.KindScout
	task.Harness = soldier.HarnessOpenCode
	task.Model = "opencode/deepseek-v4.1-flash-free"
	if err := state.Save(root, task); err != nil {
		t.Fatal(err)
	}

	quotaScreen := "You've used today's free messages. They reset at 9:39 PM.\nUpgrade to OpenCode Go → /connect · Switch model → /models"
	client := &fakeHerdr{
		statuses:          map[string]string{"vx-oc-scout": "blocked"},
		readOutput:        "",
		readVisibleOutput: quotaScreen,
	}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("woke = %d, want 1", woke)
	}

	got, err := state.Load(root, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusFailed {
		t.Fatalf("Status = %q, want %q", got.Status, state.StatusFailed)
	}
	if got.Decision != nil {
		t.Errorf("Decision = %+v, want nil on harness quota failure", got.Decision)
	}
	if got.Failure == nil || got.Failure.Class != state.FailureQuotaExhausted {
		t.Fatalf("Failure = %+v, want class %q", got.Failure, state.FailureQuotaExhausted)
	}
	if !strings.Contains(got.Output, "free messages") {
		t.Errorf("Output = %q, want preserved visible quota screen", got.Output)
	}

	wakes, _, err := sentinel.DrainAll(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(wakes) != 1 {
		t.Fatalf("len(wakes) = %d, want 1", len(wakes))
	}
	if wakes[0].FailureClass != state.FailureQuotaExhausted {
		t.Errorf("wake FailureClass = %q, want %q", wakes[0].FailureClass, state.FailureQuotaExhausted)
	}
	reason := sentinel.WakeReason(wakes, nil)
	if !strings.Contains(reason, "quota_exhausted") {
		t.Errorf("WakeReason = %q, want failure class included", reason)
	}
}

func TestTick_IdleSoldierWithQuotaErrorSettlesFailedInsteadOfUnconfirmed(t *testing.T) {
	home := t.TempDir()
	root := projectRoot(home, "proj-claude-quota")

	task := newRunningTask(t, root, "vx-claude-scout")
	task.Kind = state.KindScout
	task.Harness = soldier.HarnessClaude
	task.Model = "sonnet"
	if err := state.Save(root, task); err != nil {
		t.Fatal(err)
	}

	client := &fakeHerdr{
		statuses:   map[string]string{"vx-claude-scout": "idle"},
		readOutput: "You've hit your 5-hour limit · resets at 8:00 PM",
	}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("woke = %d, want 1", woke)
	}

	got, err := state.Load(root, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusFailed {
		t.Fatalf("Status = %q, want %q", got.Status, state.StatusFailed)
	}
	if got.Failure == nil || got.Failure.Class != state.FailureQuotaExhausted {
		t.Fatalf("Failure = %+v, want class %q", got.Failure, state.FailureQuotaExhausted)
	}
}
