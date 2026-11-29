package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/isaias-alt/vexillum/internal/camp"
	"github.com/isaias-alt/vexillum/internal/herdr"
	vxproject "github.com/isaias-alt/vexillum/internal/project"
	"github.com/isaias-alt/vexillum/internal/report"
	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

// fakeHerdr is a minimal herdr.Client for testing the CLI wiring, not the
// underlying orchestration logic (that's covered in internal/soldier).
type fakeHerdr struct {
	tabID, paneID string
	promptStatus  string
	promptErr     error
	readOutput    string
	tabCloseErr   error
	createTabErr  error

	readVisibleOutput string
	readVisibleErr    error
	waitStatus        string
	waitErr           error

	lastAgentArgs []string
	promptCalls   []string
	promptNames   []string
	tabClosed     bool
	tabClosedIDs  []string
}

func (f *fakeHerdr) CreateTab(workspaceID, cwd, label string, env ...string) (string, string, error) {
	if f.createTabErr != nil {
		return "", "", f.createTabErr
	}
	return f.tabID, f.paneID, nil
}
func (f *fakeHerdr) AgentStart(name, kind, paneID string, agentArgs ...string) error {
	f.lastAgentArgs = agentArgs
	return nil
}
func (f *fakeHerdr) AgentSendKeys(name string, keys ...string) error { return nil }
func (f *fakeHerdr) AgentReady(name string) (bool, error)            { return true, nil }
func (f *fakeHerdr) AgentStatus(name string) (string, error)         { return f.promptStatus, nil }
func (f *fakeHerdr) AgentPrompt(name, text string, until []string, timeoutMS int) (string, error) {
	f.promptCalls = append(f.promptCalls, text)
	f.promptNames = append(f.promptNames, name)
	if f.promptErr != nil {
		return "", f.promptErr
	}
	return f.promptStatus, nil
}
func (f *fakeHerdr) AgentRead(name string, lines int) (string, error) { return f.readOutput, nil }
func (f *fakeHerdr) AgentReadVisible(name string) (string, error) {
	return f.readVisibleOutput, f.readVisibleErr
}
func (f *fakeHerdr) AgentWait(name string, until []string, timeoutMS int) (string, error) {
	return f.waitStatus, f.waitErr
}
func (f *fakeHerdr) TabClose(tabID string) error {
	f.tabClosed = true
	f.tabClosedIDs = append(f.tabClosedIDs, tabID)
	return f.tabCloseErr
}

// refuseInsideVexillumHome catches running a project command from
// inside a camp's own worktree - a real bug caught live: a commander
// cd'd into a task's camp to inspect it, then dispatched a second
// mission without cd-ing back, creating a whole separate camp pool
// keyed off the camp's own path (invisible to every future command run
// correctly from the real project root).
func TestRefuseInsideVexillumHome(t *testing.T) {
	vexillumHome := filepath.Join(t.TempDir(), ".vexillum")
	campPath := filepath.Join(vexillumHome, "myproject-abc12345", "1", "myproject")
	if err := os.MkdirAll(campPath, 0o755); err != nil {
		t.Fatalf("mkdir camp path: %v", err)
	}

	if err := refuseInsideVexillumHome(campPath, vexillumHome); err == nil {
		t.Error("expected an error when projectDir is inside vexillumHome")
	}

	realProject := t.TempDir()
	if err := refuseInsideVexillumHome(realProject, vexillumHome); err != nil {
		t.Errorf("expected no error for a real project dir outside vexillumHome, got: %v", err)
	}
}

func TestParseDispatchArgs(t *testing.T) {
	cases := []struct {
		name        string
		args        []string
		wantPrompt  string
		wantKind    state.Kind
		wantModel   string
		wantEffort  string
		wantProfile string
		wantErr     bool
	}{
		{"defaults to mission", []string{"do", "the", "thing"}, "do the thing", state.KindMission, "", "", "", false},
		{"explicit mission", []string{"--kind", "mission", "do it"}, "do it", state.KindMission, "", "", "", false},
		{"explicit scout", []string{"--kind", "scout", "look into it"}, "look into it", state.KindScout, "", "", "", false},
		{"unknown kind", []string{"--kind", "bogus", "x"}, "", "", "", "", "", true},
		{"kind without value", []string{"--kind"}, "", "", "", "", "", true},
		{"missing prompt", []string{"--kind", "scout"}, "", "", "", "", "", true},
		{"model and effort", []string{"--model", "haiku", "--effort", "low", "do it"}, "do it", state.KindMission, "haiku", "low", "", false},
		{"model without value", []string{"--model"}, "", "", "", "", "", true},
		{"effort without value", []string{"--effort"}, "", "", "", "", "", true},
		{"flags mixed with prompt words", []string{"do", "--model", "sonnet", "the", "thing"}, "do the thing", state.KindMission, "sonnet", "", "", false},
		{"profile", []string{"--profile", "mission-big", "do it"}, "do it", state.KindMission, "", "", "mission-big", false},
		{"profile with explicit override", []string{"--profile", "mission-big", "--effort", "max", "do it"}, "do it", state.KindMission, "", "max", "mission-big", false},
		{"profile without value", []string{"--profile"}, "", "", "", "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			prompt, kind, model, effort, profile, err := parseDispatchArgs(c.args)
			if c.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if prompt != c.wantPrompt || kind != c.wantKind || model != c.wantModel || effort != c.wantEffort || profile != c.wantProfile {
				t.Errorf("got prompt=%q kind=%q model=%q effort=%q profile=%q, want prompt=%q kind=%q model=%q effort=%q profile=%q",
					prompt, kind, model, effort, profile, c.wantPrompt, c.wantKind, c.wantModel, c.wantEffort, c.wantProfile)
			}
		})
	}
}

func initDispatchTestProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "symbolic-ref", "HEAD", "refs/heads/main")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("symbolic-ref: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("writing README: %v", err)
	}
	cmd = exec.Command("git", "add", "README.md")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "initial")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	return dir
}

// vx dispatch refuses on a project that was never `vx init`-ed.
func TestRunDispatch_RefusesUninitializedProject(t *testing.T) {
	project := t.TempDir()
	home := t.TempDir()

	var out bytes.Buffer
	code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "", "", "", &fakeHerdr{}, &out, &out)

	if code == 0 {
		t.Fatal("expected non-zero exit for an uninitialized project")
	}
	if !strings.Contains(out.String(), "vx init") {
		t.Errorf("expected the error to suggest running vx init, got: %s", out.String())
	}
}

// A successful dispatch creates a camp, runs the soldier, and reports the
// task id and status.
func TestRunDispatch_Success(t *testing.T) {
	project := initDispatchTestProject(t)
	if err := writeLocalConfig(filepath.Join(project, ".vexillum")); err != nil {
		t.Fatalf("writing local config: %v", err)
	}
	home := t.TempDir()

	client := &fakeHerdr{tabID: "w1:t1", paneID: "w1:p1", promptStatus: "done", readOutput: "did the thing"}

	var out bytes.Buffer
	code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "", "", "", client, &out, &out)

	if code != 0 {
		t.Fatalf("expected exit 0, got %d: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "status=done") {
		t.Errorf("expected output to report status=done, got: %s", out.String())
	}
	if !strings.Contains(out.String(), "did the thing") {
		t.Errorf("expected output to include the transcript, got: %s", out.String())
	}
}

// A dispatch with --model/--effort threads both through to the real
// claude launch (client.AgentStart's agentArgs) unexamined - vexillum
// validates them but never decides which ones to use (the commander does).
func TestRunDispatch_PassesModelEffortToClaude(t *testing.T) {
	project := initDispatchTestProject(t)
	if err := writeLocalConfig(filepath.Join(project, ".vexillum")); err != nil {
		t.Fatalf("writing local config: %v", err)
	}
	home := t.TempDir()

	client := &fakeHerdr{tabID: "w1:t1", paneID: "w1:p1", promptStatus: "done", readOutput: "did the thing"}

	var out bytes.Buffer
	code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "haiku", "low", "", client, &out, &out)

	if code != 0 {
		t.Fatalf("expected exit 0, got %d: %s", code, out.String())
	}
	want := []string{"--dangerously-skip-permissions", "--prompt-suggestions", "false", "--model", "haiku", "--effort", "low"}
	if !slices.Equal(client.lastAgentArgs, want) {
		t.Errorf("got agent args %v, want %v", client.lastAgentArgs, want)
	}
}

// dispatchedTask loads the one task a dispatch into a fresh home created.
func dispatchedTask(t *testing.T, project, home string) state.Task {
	t.Helper()
	projectRoot, err := vxproject.Root(home, project)
	if err != nil {
		t.Fatalf("project.Root: %v", err)
	}
	tasks, unreadable, err := state.List(projectRoot)
	if err != nil || len(unreadable) != 0 || len(tasks) != 1 {
		t.Fatalf("state.List = %d tasks, %d unreadable, %v; want exactly one readable task", len(tasks), len(unreadable), err)
	}
	return tasks[0]
}

// The harness resolved at dispatch is persisted on the task: an unset one is
// recorded as claude, so the record never depends on a later default.
func TestRunDispatch_PersistsTheHarness(t *testing.T) {
	for _, harness := range []string{"", "claude"} {
		t.Run("harness="+harness, func(t *testing.T) {
			project := initDispatchTestProject(t)
			if err := writeLocalConfig(filepath.Join(project, ".vexillum")); err != nil {
				t.Fatalf("writing local config: %v", err)
			}
			home := t.TempDir()
			client := &fakeHerdr{tabID: "w1:t1", paneID: "w1:p1", promptStatus: "done", readOutput: "did the thing"}

			var out bytes.Buffer
			if code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "", "", harness, client, &out, &out); code != 0 {
				t.Fatalf("expected exit 0, got %d: %s", code, out.String())
			}
			if got := dispatchedTask(t, project, home).Harness; got != "claude" {
				t.Errorf("task.Harness = %q, want claude", got)
			}
		})
	}
}

// A reserved harness with no implementation is refused before a camp is
// acquired or a task written, with a clear error.
func TestRunDispatch_RefusesAHarnessWithNoImplementation(t *testing.T) {
	for _, harness := range []string{"gemini"} {
		t.Run(harness, func(t *testing.T) {
			project := initDispatchTestProject(t)
			if err := writeLocalConfig(filepath.Join(project, ".vexillum")); err != nil {
				t.Fatalf("writing local config: %v", err)
			}
			home := t.TempDir()
			client := &fakeHerdr{tabID: "w1:t1", paneID: "w1:p1", promptStatus: "done"}

			var out bytes.Buffer
			code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "", "", harness, client, &out, &out)

			if code == 0 {
				t.Fatal("expected a non-zero exit for a harness with no implementation")
			}
			if !strings.Contains(out.String(), harness) || !strings.Contains(out.String(), "supported: agy, claude") {
				t.Errorf("expected the error to name the harness and the supported ones, got: %s", out.String())
			}
			projectRoot, err := vxproject.Root(home, project)
			if err != nil {
				t.Fatalf("project.Root: %v", err)
			}
			if tasks, _, _ := state.List(projectRoot); len(tasks) != 0 {
				t.Errorf("expected no task to be created, got %d", len(tasks))
			}
			if client.lastAgentArgs != nil || len(client.promptCalls) != 0 {
				t.Errorf("expected no agent to be started, got args %v and %d prompts", client.lastAgentArgs, len(client.promptCalls))
			}
		})
	}
}

// resolveProfile hands the profile's harness back; a pi profile passes the
// model/effort validation Dispatch runs next, and so does an opencode one.
func TestResolveProfile_Harness(t *testing.T) {
	project := t.TempDir()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".vexillum"), 0o755); err != nil {
		t.Fatal(err)
	}
	models := `{"profiles": {"pi-scout": {"model": "anthropic/claude-haiku-4-5", "effort": "low", "when": "x", "harness": "pi"}, "oc-scout": {"model": "opencode/glm-5.3-flash-free#high", "effort": "e", "when": "x", "harness": "opencode"}, "mission-big": {"harness": "claude"}}}`
	if err := os.WriteFile(filepath.Join(project, ".vexillum", "models.json"), []byte(models), 0o644); err != nil {
		t.Fatal(err)
	}

	_, _, h, err := resolveProfile(project, home, "mission-big", "", "")
	if err != nil || h != "claude" {
		t.Errorf("mission-big harness = %q, %v; want claude", h, err)
	}
	_, _, h, err = resolveProfile(project, home, "scout-facts", "", "")
	if err != nil || h != "" {
		t.Errorf("scout-facts harness = %q, %v; want none", h, err)
	}
	_, _, h, err = resolveProfile(project, home, "default", "", "")
	if err != nil || h != "" {
		t.Errorf("default harness = %q, %v; want none", h, err)
	}
	m, e, h, err := resolveProfile(project, home, "pi-scout", "", "")
	if err != nil || h != "pi" {
		t.Fatalf("pi-scout = %q %q %q, %v", m, e, h, err)
	}
	if err := soldier.ValidateModelEffort(h, m, e); err != nil {
		t.Errorf("validating the pi profile: %v", err)
	}
	// An explicit --model still wins over the profile, and is validated as pi's.
	m, e, h, _ = resolveProfile(project, home, "pi-scout", "sonnet", "")
	if err := soldier.ValidateModelEffort(h, m, e); err == nil || !strings.Contains(err.Error(), "provider/id") {
		t.Errorf("a claude alias on a pi profile: got %v, want a provider/id error", err)
	}
	m, e, h, err = resolveProfile(project, home, "oc-scout", "", "")
	if err != nil || h != "opencode" {
		t.Fatalf("oc-scout = %q %q %q, %v", m, e, h, err)
	}
	if err := soldier.ValidateModelEffort(h, m, e); err != nil {
		t.Errorf("validating the opencode profile: %v", err)
	}
	// An explicit claude alias on an opencode profile is refused as opencode's.
	m, e, h, _ = resolveProfile(project, home, "oc-scout", "sonnet", "")
	if err := soldier.ValidateModelEffort(h, m, e); err == nil || !strings.Contains(err.Error(), "provider/model") {
		t.Errorf("a claude alias on an opencode profile: got %v, want a provider/model error", err)
	}
}

// chmodBeforePromptHerdr wraps fakeHerdr to make dir (the project's tasks
// directory) read-only right as the prompt is submitted - after
// RunInHerdr's own early saves (persisting running state, persisting
// pre-prompt state) have already succeeded normally, but before its
// final save (herdr_run.go, right after AgentPrompt returns). Used to
// reproduce a final save failing after a real outcome was already
// computed, without touching the earlier saves the task under test
// depends on succeeding.
type chmodBeforePromptHerdr struct {
	*fakeHerdr
	dir string
}

func (c *chmodBeforePromptHerdr) AgentPrompt(name, text string, until []string, timeoutMS int) (string, error) {
	if err := os.Chmod(c.dir, 0o555); err != nil {
		return "", err
	}
	return c.fakeHerdr.AgentPrompt(name, text, until, timeoutMS)
}

// A soldier the probe saw working is reported as still running, and the line
// no longer blames a probe that now ends as soon as the soldier is working.
func TestRunDispatch_WorkingSoldierReportsStillRunning(t *testing.T) {
	project := initDispatchTestProject(t)
	if err := writeLocalConfig(filepath.Join(project, ".vexillum")); err != nil {
		t.Fatalf("writing local config: %v", err)
	}
	home := t.TempDir()
	client := &fakeHerdr{tabID: "w1:t1", paneID: "w1:p1", promptStatus: "working", promptErr: &herdr.APIError{Code: "timeout", Message: "the soldier is working"}}

	var out bytes.Buffer
	if code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "", "", "", client, &out, &out); code != 0 {
		t.Fatalf("runDispatch = %d: %s", code, out.String())
	}
	got := out.String()
	if !strings.Contains(got, "status=running") || !strings.Contains(got, "still running - the sentinel will record its final status") {
		t.Errorf("output lacks the running status and message:\n%s", got)
	}
	if strings.Contains(got, "quick-settle") {
		t.Errorf("output names the quick-settle probe, which is an internal detail:\n%s", got)
	}
}

// Regression test for a narrower bug the review step caught in the
// camp-slot-leak fix itself: forcing a failed RunInHerdr result to
// StatusFailed must only happen for the specific case it's meant for
// (CreateTab failing before RunInHerdr ever saves anything of its own),
// never for a task that reached a real outcome (Done) whose unrelated
// final save happened to fail - overwriting that would discard the
// soldier's actual result in favor of a fabricated Failed status.
func TestRunDispatch_FinalSaveFails_DoesNotOverwriteRealOutcome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root, permission checks don't apply")
	}

	project := initDispatchTestProject(t)
	if err := writeLocalConfig(filepath.Join(project, ".vexillum")); err != nil {
		t.Fatalf("writing local config: %v", err)
	}
	home := t.TempDir()

	projectRoot, err := vxproject.Root(home, project)
	if err != nil {
		t.Fatalf("project.Root: %v", err)
	}
	tasksDir := filepath.Join(projectRoot, "tasks")
	t.Cleanup(func() { _ = os.Chmod(tasksDir, 0o755) })

	client := &chmodBeforePromptHerdr{
		fakeHerdr: &fakeHerdr{tabID: "w1:t1", paneID: "w1:p1", promptStatus: "done", readOutput: "did the thing"},
		dir:       tasksDir,
	}

	var out bytes.Buffer
	code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "", "", "", client, &out, &out)
	if code == 0 {
		t.Fatalf("expected non-zero exit when the final save fails, got 0: %s", out.String())
	}
	if err := os.Chmod(tasksDir, 0o755); err != nil {
		t.Fatalf("restoring tasks dir permissions: %v", err)
	}

	tasks, _, err := state.List(projectRoot)
	if err != nil {
		t.Fatalf("state.List: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected exactly 1 persisted task, got %d", len(tasks))
	}
	if got := tasks[0].Status; got != state.StatusRunning {
		t.Errorf("expected the task's last successfully persisted status (Running) to survive a failed final save, got %s - it must never be overwritten to Failed just because an unrelated later save failed", got)
	}
}

// Regression test for a review finding on the camp-slot-leak fix itself:
// the state.Save call it adds right after camp.Acquire can itself fail,
// and if that leaves the just-leased slot durably marked leased in
// pool.json with no task file ever written, the exact bug this fix exists
// to close just reappears one step earlier. Verifies the slot is instead
// given back to the pool: a dispatch that hits this failure must not
// leave the pool's first slot permanently unavailable to the very next
// dispatch.
func TestRunDispatch_PersistingAcquiredCampFails_SlotIsStruck(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root, permission checks don't apply")
	}

	project := initDispatchTestProject(t)
	if err := writeLocalConfig(filepath.Join(project, ".vexillum")); err != nil {
		t.Fatalf("writing local config: %v", err)
	}
	home := t.TempDir()

	projectRoot, err := vxproject.Root(home, project)
	if err != nil {
		t.Fatalf("project.Root: %v", err)
	}
	tasksDir := filepath.Join(projectRoot, "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatalf("pre-creating tasks dir: %v", err)
	}
	if err := os.Chmod(tasksDir, 0o555); err != nil {
		t.Fatalf("chmod tasks dir read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(tasksDir, 0o755) })

	var setupOut bytes.Buffer
	code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "", "", "", &fakeHerdr{}, &setupOut, &setupOut)
	if code == 0 {
		t.Fatal("expected non-zero exit when persisting the acquired camp fails")
	}

	if err := os.Chmod(tasksDir, 0o755); err != nil {
		t.Fatalf("restoring tasks dir permissions: %v", err)
	}

	tasks, _, err := state.List(projectRoot)
	if err != nil {
		t.Fatalf("state.List: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("expected no task file to exist (the save that would have written it failed), got %d", len(tasks))
	}

	// If slot 1 leaked (left leased with no task to ever strike it), this
	// second, otherwise-ordinary dispatch would be forced onto a fresh
	// slot 2 instead of reusing it.
	client := &fakeHerdr{tabID: "w1:t2", paneID: "w1:p2", promptStatus: "done", readOutput: "did the thing"}
	var out bytes.Buffer
	if code := runDispatch(project, home, "w1", "do another thing", state.KindMission, "", "", "", client, &out, &out); code != 0 {
		t.Fatalf("expected the follow-up dispatch to succeed, got exit %d: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "camp_slot=1 ") {
		t.Errorf("expected the follow-up dispatch to reuse struck slot 1, got: %s", out.String())
	}
}

// Regression test for the camp-slot leak: if CreateTab fails after
// camp.Acquire already durably leased a pool slot to the task, the task
// must still be loadable (with that camp slot recorded) and strikable -
// not permanently stranded with a leased slot no task file references.
func TestRunDispatch_CreateTabFails_TaskIsRecoverable(t *testing.T) {
	project := initDispatchTestProject(t)
	if err := writeLocalConfig(filepath.Join(project, ".vexillum")); err != nil {
		t.Fatalf("writing local config: %v", err)
	}
	home := t.TempDir()

	client := &fakeHerdr{createTabErr: &herdr.APIError{Code: "not_found", Message: "workspace not found"}}

	var out bytes.Buffer
	code := runDispatch(project, home, "w1", "do a thing", state.KindMission, "", "", "", client, &out, &out)
	if code == 0 {
		t.Fatalf("expected non-zero exit when CreateTab fails, got 0: %s", out.String())
	}

	projectRoot, err := vxproject.Root(home, project)
	if err != nil {
		t.Fatalf("project.Root: %v", err)
	}
	tasks, _, err := state.List(projectRoot)
	if err != nil {
		t.Fatalf("state.List: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected exactly 1 persisted task after the failed dispatch, got %d", len(tasks))
	}
	task := tasks[0]
	if task.Status != state.StatusFailed {
		t.Errorf("expected the stranded task to be marked Failed, got %s", task.Status)
	}
	if task.CampSlot == 0 {
		t.Fatal("expected the task to record the camp slot camp.Acquire already leased it")
	}

	// The pool slot camp.Acquire leased to this task must now be
	// strikable - previously this was permanently stuck, since both
	// strike and redispatch require state.Load to succeed first, and no
	// task file existed for it at all.
	out.Reset()
	if code := runStrike(project, home, task.ID, strikeOptions{}, &fakeHerdr{}, &out, &out); code != 0 {
		t.Fatalf("expected the stranded task's camp to be strikable, got exit %d: %s", code, out.String())
	}
}

// landTestMission acquires a camp for a fresh mission task, commits one
// change to it, and persists the task - the shape a mission ready to land
// has. Returns the task and its camp.
func landTestMission(t *testing.T, project, home string) (state.Task, camp.Camp) {
	t.Helper()
	task, err := state.New(state.KindMission, "do a thing")
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	c, err := camp.Acquire(project, home, task.ID)
	if err != nil {
		t.Fatalf("camp.Acquire: %v", err)
	}
	if err := os.WriteFile(filepath.Join(c.Path, "change.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("writing change: %v", err)
	}
	cmd := exec.Command("git", "add", "-A")
	cmd.Dir = c.Path
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	cmd = exec.Command("git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "change")
	cmd.Dir = c.Path
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	task.CampSlot = c.Slot
	task.CampPath = c.Path
	task.CampBranch = c.Branch
	task.HerdrTabID = "w1:t1"
	task.Status = state.StatusDone
	projectRoot, err := vxproject.Root(home, project)
	if err != nil {
		t.Fatalf("project.Root: %v", err)
	}
	if err := state.Save(projectRoot, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	return task, c
}

// A successful land fast-forwards the base branch AND automatically
// strikes the mission's camp - the operator no longer chains a manual
// 'vx strike' afterward. Verified two ways: the herdr pane got
// closed (soldier.StrikeInHerdr's own side effect), and the pool slot
// is no longer leased so a second 'vx strike' on the same task has
// nothing left to do.
func TestRunLand_AutoStrikesCamp(t *testing.T) {
	project := initDispatchTestProject(t)
	home := t.TempDir()
	task, _ := landTestMission(t, project, home)

	client := &fakeHerdr{}
	var out bytes.Buffer
	if code := runLand(project, home, task.ID, client, &out, &out); code != 0 {
		t.Fatalf("runLand: expected exit 0, got %d: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "landed:") || !strings.Contains(out.String(), "struck:") {
		t.Errorf("expected output to report both landing and striking, got: %s", out.String())
	}
	if !client.tabClosed {
		t.Error("expected land to close the soldier's herdr pane via the strike path")
	}

	// The camp is already struck - a second, independent strike call
	// for the same task is idempotent: nothing to release, no refusal.
	out.Reset()
	code := runStrike(project, home, task.ID, strikeOptions{}, &fakeHerdr{}, &out, &out)
	if code != 0 || strings.Contains(out.String(), "not leased") {
		t.Fatalf("expected a follow-up 'vx strike' to be a no-op success, got exit %d: %s", code, out.String())
	}
}

// A land that's refused (dirty checkout, or a diverged branch) never
// touches the camp: no automatic strike runs, the pane is never closed,
// and the camp remains leased and landable/strikable once the underlying
// problem is fixed.
func TestRunLand_RefusalLeavesCampUntouched(t *testing.T) {
	project := initDispatchTestProject(t)
	home := t.TempDir()
	task, _ := landTestMission(t, project, home)

	// Make the project's own checkout dirty so camp.Land refuses before
	// ever attempting the merge.
	if err := os.WriteFile(filepath.Join(project, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatalf("writing dirty file: %v", err)
	}

	client := &fakeHerdr{}
	var out bytes.Buffer
	code := runLand(project, home, task.ID, client, &out, &out)
	if code == 0 {
		t.Fatalf("expected a non-zero exit for a refused land, got 0: %s", out.String())
	}
	if strings.Contains(out.String(), "struck:") {
		t.Errorf("a refused land must never report a strike, got: %s", out.String())
	}
	if client.tabClosed {
		t.Error("a refused land must never close the soldier's herdr pane")
	}

	// The camp is still leased and untouched: striking it directly still
	// refuses too, since the mission's commit never actually landed.
	out.Reset()
	code = runStrike(project, home, task.ID, strikeOptions{}, &fakeHerdr{}, &out, &out)
	if code == 0 {
		t.Fatalf("expected strike to still refuse an un-landed camp, got exit 0: %s", out.String())
	}
}

// The rare case: the fast-forward merge itself succeeds, but the
// automatic strike that follows fails (here, because the soldier left
// uncommitted junk in its own camp worktree - camp.Land only checks the
// PROJECT checkout is clean, not the camp's). land must report both
// outcomes plainly - the merge is not undone, and the failure is not
// swallowed - and leave the camp for a manual 'vx strike' to
// retry.
func TestRunLand_MergeSucceedsButAutoStrikeFails(t *testing.T) {
	project := initDispatchTestProject(t)
	home := t.TempDir()
	task, c := landTestMission(t, project, home)

	if err := os.WriteFile(filepath.Join(c.Path, "leftover.txt"), []byte("oops\n"), 0o644); err != nil {
		t.Fatalf("writing uncommitted leftover file in the camp: %v", err)
	}

	client := &fakeHerdr{}
	var out bytes.Buffer
	code := runLand(project, home, task.ID, client, &out, &out)
	if code == 0 {
		t.Fatalf("expected a non-zero exit when the automatic strike fails, got 0: %s", out.String())
	}
	if !strings.Contains(out.String(), "landed:") {
		t.Errorf("expected the merge success to still be reported, got: %s", out.String())
	}
	if !strings.Contains(out.String(), "automatic strike failed") {
		t.Errorf("expected the strike failure to be reported plainly, got: %s", out.String())
	}
	if !strings.Contains(out.String(), "vx strike "+task.ID) {
		t.Errorf("expected land to point the operator at a manual 'vx strike %s', got: %s", task.ID, out.String())
	}
	if client.tabClosed {
		t.Error("a failed strike must never close the herdr pane")
	}

	// Verify the merge genuinely landed despite the strike failure.
	head := runGitOutput(t, project, "rev-parse", "HEAD")
	campHead := runGitOutput(t, c.Path, "rev-parse", "HEAD")
	if head != campHead {
		t.Errorf("expected the project checkout to have fast-forwarded to the camp's HEAD despite the strike failure, got project=%s camp=%s", head, campHead)
	}

	// Clean up the leftover file and confirm a manual strike now
	// succeeds, proving the camp was left in a recoverable state.
	if err := os.Remove(filepath.Join(c.Path, "leftover.txt")); err != nil {
		t.Fatalf("removing leftover file: %v", err)
	}
	out.Reset()
	if code := runStrike(project, home, task.ID, strikeOptions{}, &fakeHerdr{}, &out, &out); code != 0 {
		t.Fatalf("expected the manual follow-up strike to succeed once the camp is clean, got %d: %s", code, out.String())
	}
}

func runGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (in %s): %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// A malformed task id (here, a path traversal attempt) must never reach
// state.Load/camp.Resolve's filepath.Join calls - it is rejected up
// front, before runLand touches the filesystem at all.
func TestRunLand_RejectsInvalidTaskID(t *testing.T) {
	var out bytes.Buffer
	code := runLand("/does/not/matter", "/does/not/matter", "../../etc/passwd", &fakeHerdr{}, &out, &out)

	if code == 0 {
		t.Fatal("expected non-zero exit for an invalid task id")
	}
	if !strings.Contains(out.String(), "invalid task id") {
		t.Errorf("expected the error to name the invalid task id, got: %s", out.String())
	}
}

func TestRunStrike_RejectsInvalidTaskID(t *testing.T) {
	var out bytes.Buffer
	code := runStrike("/does/not/matter", "/does/not/matter", "../../etc/passwd", strikeOptions{}, &fakeHerdr{}, &out, &out)

	if code == 0 {
		t.Fatal("expected non-zero exit for an invalid task id")
	}
	if !strings.Contains(out.String(), "invalid task id") {
		t.Errorf("expected the error to name the invalid task id, got: %s", out.String())
	}
}

// newStrikeTestScoutTask creates a fresh camp (clean, trivially "landed"
// since it carries no commits of its own yet) for a scout task and
// persists it - the shape a scout ready to strike has, minus its report.
func newStrikeTestScoutTask(t *testing.T, project, home string) (state.Task, string) {
	t.Helper()
	task, err := state.New(state.KindScout, "look into it")
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	c, err := camp.Acquire(project, home, task.ID)
	if err != nil {
		t.Fatalf("camp.Acquire: %v", err)
	}
	task.CampSlot = c.Slot
	task.CampPath = c.Path
	task.CampBranch = c.Branch
	task.HerdrAgentName = "vx-look-into-it"
	task.Status = state.StatusDone
	projectRoot, err := vxproject.Root(home, project)
	if err != nil {
		t.Fatalf("project.Root: %v", err)
	}
	if err := state.Save(projectRoot, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	return task, projectRoot
}

// The report gate (docs/ decisions, point 5): a scout with no report file
// is refused.
func TestRunStrike_RefusesScoutWithoutReport(t *testing.T) {
	project := initDispatchTestProject(t)
	home := t.TempDir()
	task, projectRoot := newStrikeTestScoutTask(t, project, home)

	var out bytes.Buffer
	code := runStrike(project, home, task.ID, strikeOptions{}, &fakeHerdr{}, &out, &out)

	if code == 0 {
		t.Fatal("expected a non-zero exit for a scout with no report")
	}
	wantPath := report.Path(projectRoot, task.HerdrAgentName, task.ID)
	if !strings.Contains(out.String(), wantPath) {
		t.Errorf("expected the refusal to name the missing report path %q, got: %s", wantPath, out.String())
	}
}

// A scout whose report exists strikes normally, no --force needed.
func TestRunStrike_ScoutWithReportSucceeds(t *testing.T) {
	project := initDispatchTestProject(t)
	home := t.TempDir()
	task, projectRoot := newStrikeTestScoutTask(t, project, home)

	if err := os.MkdirAll(report.Dir(projectRoot), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(report.Path(projectRoot, task.HerdrAgentName, task.ID), []byte("# findings\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var out bytes.Buffer
	code := runStrike(project, home, task.ID, strikeOptions{}, &fakeHerdr{}, &out, &out)

	if code != 0 {
		t.Fatalf("expected exit 0 for a scout with a report, got %d: %s", code, out.String())
	}
}

// --force skips the report check for a scout with no report - the
// explicit, logged escape hatch, never a silent default.
func TestRunStrike_ForceSkipsReportGate(t *testing.T) {
	project := initDispatchTestProject(t)
	home := t.TempDir()
	task, _ := newStrikeTestScoutTask(t, project, home)

	var out bytes.Buffer
	code := runStrike(project, home, task.ID, strikeOptions{Force: true}, &fakeHerdr{}, &out, &out)

	if code != 0 {
		t.Fatalf("expected exit 0 with --force despite the missing report, got %d: %s", code, out.String())
	}
}

// A mission is never gated on a report, even with --force absent -
// missions don't have one, optional or otherwise (a report is exclusive to
// scouts).
func TestRunStrike_MissionNeverRequiresReport(t *testing.T) {
	project := initDispatchTestProject(t)
	home := t.TempDir()

	task, err := state.New(state.KindMission, "do a thing")
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	c, err := camp.Acquire(project, home, task.ID)
	if err != nil {
		t.Fatalf("camp.Acquire: %v", err)
	}
	task.CampSlot = c.Slot
	task.CampPath = c.Path
	task.CampBranch = c.Branch
	task.HerdrAgentName = "vx-do-a-thing"
	task.Status = state.StatusDone
	projectRoot, err := vxproject.Root(home, project)
	if err != nil {
		t.Fatalf("project.Root: %v", err)
	}
	if err := state.Save(projectRoot, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	var out bytes.Buffer
	code := runStrike(project, home, task.ID, strikeOptions{}, &fakeHerdr{}, &out, &out)

	if code != 0 {
		t.Fatalf("expected exit 0 for a mission with no report, got %d: %s", code, out.String())
	}
}

// vx strike <task-id> --force parses regardless of flag/arg order.
func TestParseStrikeArgs(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantTaskID string
		want       strikeOptions
		wantErr    bool
	}{
		{"task id only", []string{"abc123"}, "abc123", strikeOptions{}, false},
		{"force after id", []string{"abc123", "--force"}, "abc123", strikeOptions{Force: true}, false},
		{"force before id", []string{"--force", "abc123"}, "abc123", strikeOptions{Force: true}, false},
		{"discard", []string{"abc123", "--discard"}, "abc123", strikeOptions{Discard: true}, false},
		{"force and discard", []string{"--discard", "abc123", "--force"}, "abc123", strikeOptions{Force: true, Discard: true}, false},
		{"missing task id", []string{"--force"}, "", strikeOptions{}, true},
		{"no args", []string{}, "", strikeOptions{}, true},
		{"two positional args", []string{"abc123", "def456"}, "", strikeOptions{}, true},
		{"unknown flag", []string{"abc123", "--nope"}, "", strikeOptions{}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			taskID, opts, err := parseStrikeArgs(c.args)
			if c.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if taskID != c.wantTaskID || opts != c.want {
				t.Errorf("got taskID=%q opts=%+v, want taskID=%q opts=%+v", taskID, opts, c.wantTaskID, c.want)
			}
		})
	}
}

func TestResolveProfile(t *testing.T) {
	project := t.TempDir()
	home := t.TempDir()

	t.Run("no profile is a no-op", func(t *testing.T) {
		m, e, _, err := resolveProfile(project, home, "", "haiku", "")
		if err != nil || m != "haiku" || e != "" {
			t.Errorf("got %q %q %v", m, e, err)
		}
	})
	t.Run("profile fills both", func(t *testing.T) {
		m, e, _, err := resolveProfile(project, home, "mission-big", "", "")
		if err != nil || m != "sonnet" || e != "high" {
			t.Errorf("got %q %q %v", m, e, err)
		}
	})
	t.Run("explicit flags win", func(t *testing.T) {
		m, e, _, err := resolveProfile(project, home, "mission-big", "opus", "")
		if err != nil || m != "opus" || e != "high" {
			t.Errorf("got %q %q %v", m, e, err)
		}
		m, e, _, err = resolveProfile(project, home, "mission-big", "", "max")
		if err != nil || m != "sonnet" || e != "max" {
			t.Errorf("got %q %q %v", m, e, err)
		}
	})
	t.Run("default", func(t *testing.T) {
		m, e, _, err := resolveProfile(project, home, "default", "", "")
		if err != nil || m != "sonnet" || e != "medium" {
			t.Errorf("got %q %q %v", m, e, err)
		}
	})
	t.Run("unknown lists the valid ones", func(t *testing.T) {
		_, _, _, err := resolveProfile(project, home, "nope", "", "")
		if err == nil || !strings.Contains(err.Error(), "scout-facts") || !strings.Contains(err.Error(), `"nope"`) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("project file overrides", func(t *testing.T) {
		if err := os.MkdirAll(filepath.Join(project, ".vexillum"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, ".vexillum", "models.json"), []byte(`{"profiles": {"mission-big": {"model": "opus"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		m, e, _, err := resolveProfile(project, home, "mission-big", "", "")
		if err != nil || m != "opus" || e != "high" {
			t.Errorf("got %q %q %v", m, e, err)
		}
	})
	t.Run("invalid models file is an error", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(project, ".vexillum", "models.json"), []byte(`{"default": {"model": "x"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := resolveProfile(project, home, "mission-big", "", ""); err == nil {
			t.Error("expected an error")
		}
	})
}
