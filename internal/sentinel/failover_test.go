package sentinel_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/isaias-alt/vexillum/internal/health"
	"github.com/isaias-alt/vexillum/internal/herdr"
	"github.com/isaias-alt/vexillum/internal/sentinel"
	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

// failoverHerdr records tab closes, new tabs, and agent starts so sentinel
// failover tests can verify the exact relaunch sequence without real herdr.
type failoverHerdr struct {
	fakeHerdr
	closedTabs  []string
	startedKind []string
	startedArgs [][]string
	prompted    []string
	nextTabSeq  int
}

func (f *failoverHerdr) CreateTab(workspaceID, cwd, label string, env ...string) (string, string, error) {
	f.nextTabSeq++
	return "w1:t-new", "w1:p-new", nil
}

func (f *failoverHerdr) TabClose(tabID string) error {
	f.closedTabs = append(f.closedTabs, tabID)
	return nil
}

func (f *failoverHerdr) AgentStart(name, kind, paneID string, agentArgs ...string) error {
	f.startedKind = append(f.startedKind, kind)
	f.startedArgs = append(f.startedArgs, append([]string(nil), agentArgs...))
	return nil
}

func (f *failoverHerdr) AgentPrompt(name, text string, until []string, timeoutMS int) (string, error) {
	f.prompted = append(f.prompted, name)
	// Return timeout so RunInHerdr leaves the relaunched soldier StatusRunning.
	return "", &herdr.APIError{Code: "timeout", Message: "still working"}
}

func initCleanCampRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	return dir
}

func TestTick_OpenCodeQuotaAutomaticallyFailsOverToAgy(t *testing.T) {
	home := t.TempDir()
	root := projectRoot(home, "proj-auto-failover")
	campDir := initCleanCampRepo(t)

	t.Cleanup(sentinel.SetFailoverProbes(
		func(bin string) (string, error) { return "/usr/local/bin/" + bin, nil },
		func(harness string) (int, string, error) { return 0, "", nil },
	))

	task := newRunningTask(t, root, "vx-oc-scout")
	task.Kind = state.KindScout
	task.Profile = "scout-facts-oc"
	task.Harness = soldier.HarnessOpenCode
	task.Model = "opencode/deepseek-v4.1-flash-free"
	task.Effort = "low"
	task.CampSlot = 1
	task.CampPath = campDir
	task.CampBranch = "vexillum/" + task.ID
	task.CampBase = "main"
	task.HerdrWorkspaceID = "w2P"
	task.HerdrTabID = "w2P:t5"
	task.HerdrPaneID = "w2P:p5"
	task.FallbackChain = []state.FallbackCandidate{
		{Profile: "scout-facts-agy", Harness: soldier.HarnessAgy, Model: "gemini-4-neon-low", Effort: "low"},
	}
	if err := state.Save(root, task); err != nil {
		t.Fatal(err)
	}

	client := &failoverHerdr{
		fakeHerdr: fakeHerdr{
			statuses:          map[string]string{"vx-oc-scout": "blocked"},
			readOutput:        "",
			readVisibleOutput: "You've used today's free messages. They reset at 9:39 PM.\nUpgrade to OpenCode Go → /connect",
		},
	}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Fatalf("woke = %d, want 0 (seamless failover keeps task running)", woke)
	}

	got, err := state.Load(root, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusRunning {
		t.Fatalf("Status = %q, want %q", got.Status, state.StatusRunning)
	}
	if got.Harness != soldier.HarnessAgy || got.Profile != "scout-facts-agy" || got.Model != "gemini-4-neon-low" {
		t.Errorf("relaunched task = (%q, %q, %q), want (agy, scout-facts-agy, gemini-4-neon-low)", got.Harness, got.Profile, got.Model)
	}
	if len(got.FallbackChain) != 0 {
		t.Errorf("remaining FallbackChain = %+v, want empty", got.FallbackChain)
	}
	if len(got.FailoverAttempts) != 1 || got.FailoverAttempts[0].Class != state.FailureQuotaExhausted || got.FailoverAttempts[0].Harness != soldier.HarnessOpenCode {
		t.Errorf("FailoverAttempts = %+v, want 1 opencode quota_exhausted attempt", got.FailoverAttempts)
	}
	if len(client.closedTabs) != 1 || client.closedTabs[0] != "w2P:t5" {
		t.Errorf("closedTabs = %v, want [w2P:t5]", client.closedTabs)
	}
	if len(client.startedKind) != 1 || client.startedKind[0] != "agy" {
		t.Errorf("startedKind = %v, want [agy]", client.startedKind)
	}

	// Cooldown must be recorded for the exhausted OpenCode model.
	if _, active, err := health.ActiveCooldown(root, soldier.HarnessOpenCode, "opencode/deepseek-v4.1-flash-free", time.Now().UTC()); err != nil || !active {
		t.Errorf("expected opencode/deepseek-v4.1-flash-free to be in cooldown, got active=%v err=%v", active, err)
	}
}

func TestTick_FailoverSkipsDirtyCampAndSettlesFailed(t *testing.T) {
	home := t.TempDir()
	root := projectRoot(home, "proj-dirty-camp")
	campDir := initCleanCampRepo(t)
	if err := os.WriteFile(filepath.Join(campDir, "README.md"), []byte("partial edits\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(sentinel.SetFailoverProbes(
		func(bin string) (string, error) { return "/usr/local/bin/" + bin, nil },
		func(harness string) (int, string, error) { return 0, "", nil },
	))

	task := newRunningTask(t, root, "vx-oc-mission")
	task.Kind = state.KindMission
	task.Profile = "mission-big-oc"
	task.Harness = soldier.HarnessOpenCode
	task.Model = "opencode/deepseek-v4.1-flash-free"
	task.CampSlot = 1
	task.CampPath = campDir
	task.CampBranch = "vexillum/" + task.ID
	task.CampBase = "main"
	task.HerdrWorkspaceID = "w2P"
	task.HerdrTabID = "w2P:t5"
	task.FallbackChain = []state.FallbackCandidate{
		{Profile: "mission-big-agy", Harness: soldier.HarnessAgy, Model: "gemini-4-neon-high", Effort: "high"},
	}
	if err := state.Save(root, task); err != nil {
		t.Fatal(err)
	}

	client := &failoverHerdr{
		fakeHerdr: fakeHerdr{
			statuses:          map[string]string{"vx-oc-mission": "blocked"},
			readVisibleOutput: "You've used today's free messages. They reset at 9:39 PM.",
		},
	}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("woke = %d, want 1 (dirty camp must not auto-failover)", woke)
	}
	got, err := state.Load(root, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusFailed || got.Failure == nil || got.Failure.Class != state.FailureQuotaExhausted {
		t.Fatalf("got status=%q failure=%+v, want failed quota_exhausted", got.Status, got.Failure)
	}
	if len(client.startedKind) != 0 {
		t.Errorf("must not start a new soldier on a dirty camp, started %v", client.startedKind)
	}
}

func TestTick_FailoverSkipsCoolingDownCandidate(t *testing.T) {
	home := t.TempDir()
	root := projectRoot(home, "proj-skip-cool")
	campDir := initCleanCampRepo(t)

	t.Cleanup(sentinel.SetFailoverProbes(
		func(bin string) (string, error) { return "/usr/local/bin/" + bin, nil },
		func(harness string) (int, string, error) { return 0, "", nil },
	))

	// Put pi in active auth cooldown.
	if err := health.RecordFailure(root, &state.TaskFailure{
		Class:   state.FailureAuthFailed,
		Harness: soldier.HarnessPi,
		Summary: "No API key found",
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	task := newRunningTask(t, root, "vx-claude-scout")
	task.Kind = state.KindScout
	task.Profile = "scout-facts"
	task.Harness = soldier.HarnessClaude
	task.Model = "haiku"
	task.CampSlot = 1
	task.CampPath = campDir
	task.CampBranch = "vexillum/" + task.ID
	task.CampBase = "main"
	task.HerdrWorkspaceID = "w2P"
	task.HerdrTabID = "w2P:t1"
	task.FallbackChain = []state.FallbackCandidate{
		{Profile: "scout-facts-pi", Harness: soldier.HarnessPi, Model: "anthropic/claude-haiku-4-5", Effort: "low"},
		{Profile: "scout-facts-agy", Harness: soldier.HarnessAgy, Model: "gemini-4-neon-low", Effort: "low"},
	}
	if err := state.Save(root, task); err != nil {
		t.Fatal(err)
	}

	client := &failoverHerdr{
		fakeHerdr: fakeHerdr{
			statuses:   map[string]string{"vx-claude-scout": "idle"},
			readOutput: "You've hit your 5-hour limit · resets at 8:00 PM",
		},
	}

	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	got, err := state.Load(root, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusRunning || got.Harness != soldier.HarnessAgy || got.Profile != "scout-facts-agy" {
		t.Fatalf("got (%q, %q, %q), want running on agy/scout-facts-agy (skipping cooled-down pi)", got.Status, got.Harness, got.Profile)
	}
}

func TestTick_FailoverFailsClosedWhenMissionHasNoCampBase(t *testing.T) {
	home := t.TempDir()
	root := projectRoot(home, "proj-no-base")
	campDir := initCleanCampRepo(t)

	t.Cleanup(sentinel.SetFailoverProbes(
		func(bin string) (string, error) { return "/usr/local/bin/" + bin, nil },
		func(harness string) (int, string, error) { return 0, "", nil },
	))

	task := newRunningTask(t, root, "vx-nobase")
	task.Kind = state.KindMission
	task.Harness = soldier.HarnessOpenCode
	task.Model = "opencode/deepseek-v4.1-flash-free"
	task.CampSlot = 1
	task.CampPath = campDir
	task.CampBase = "" // cannot verify commits
	task.HerdrWorkspaceID = "w2P"
	task.HerdrTabID = "w2P:t5"
	task.FallbackChain = []state.FallbackCandidate{
		{Profile: "mission-big-agy", Harness: soldier.HarnessAgy, Model: "gemini-4-neon-high", Effort: "high"},
	}
	if err := state.Save(root, task); err != nil {
		t.Fatal(err)
	}

	client := &failoverHerdr{
		fakeHerdr: fakeHerdr{
			statuses:          map[string]string{"vx-nobase": "blocked"},
			readVisibleOutput: "You've used today's free messages. They reset at 9:39 PM.",
		},
	}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("woke = %d, want 1 (unverifiable mission must not failover)", woke)
	}
	got, err := state.Load(root, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusFailed || len(client.startedKind) != 0 {
		t.Fatalf("status=%q started=%v, want failed with zero relaunches", got.Status, client.startedKind)
	}
}
