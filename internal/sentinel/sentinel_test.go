package sentinel_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/isaias-alt/vexillum/internal/herdr"
	"github.com/isaias-alt/vexillum/internal/pause"
	"github.com/isaias-alt/vexillum/internal/report"
	"github.com/isaias-alt/vexillum/internal/sentinel"
	"github.com/isaias-alt/vexillum/internal/state"
)

// fakeHerdr implements just enough of herdr.Client for these tests
// (AgentStatus is all Tick uses); the rest are no-ops.
type fakeHerdr struct {
	statuses          map[string]string
	err               error
	errFor            map[string]error // per-name error, checked before the blanket err
	readOutput        string
	readVisibleOutput string
	readVisibleErr    error
	waitStatus        string
	waitErr           error
	onStatus          func() // runs inside AgentStatus, like a write made while the call is in flight
}

func (f *fakeHerdr) CreateTab(workspaceID, cwd, label string, env ...string) (string, string, error) {
	return "", "", nil
}
func (f *fakeHerdr) AgentStart(name, kind, paneID string, agentArgs ...string) error { return nil }
func (f *fakeHerdr) AgentSendKeys(name string, keys ...string) error                 { return nil }
func (f *fakeHerdr) AgentReady(name string) (bool, error)                            { return true, nil }
func (f *fakeHerdr) AgentStatus(name string) (string, error) {
	if f.onStatus != nil {
		f.onStatus()
	}
	if err, ok := f.errFor[name]; ok {
		return "", err
	}
	if f.err != nil {
		return "", f.err
	}
	return f.statuses[name], nil
}
func (f *fakeHerdr) AgentPrompt(name, text string, until []string, timeoutMS int) (string, error) {
	return "", nil
}
func (f *fakeHerdr) AgentRead(name string, lines int) (string, error) { return f.readOutput, nil }
func (f *fakeHerdr) AgentReadVisible(name string) (string, error) {
	return f.readVisibleOutput, f.readVisibleErr
}
func (f *fakeHerdr) AgentWait(name string, until []string, timeoutMS int) (string, error) {
	return f.waitStatus, f.waitErr
}
func (f *fakeHerdr) TabClose(tabID string) error { return nil }

// projectRoot returns a namespaced project root under vexillumHome, the
// same shape internal/project.Root would produce (vexillumHome/projects/<key>),
// without needing a real project directory or git repo - Tick only cares
// that it's a subdirectory of vexillumHome/projects, and Drain/state don't
// care about its name at all.
func projectRoot(vexillumHome, name string) string {
	return filepath.Join(vexillumHome, "projects", name)
}

func runGitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func writeAndCommit(t *testing.T, dir, name, content, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
	runGitT(t, dir, "add", name)
	runGitT(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", message)
}

// newCommittedMissionCamp builds a standalone git "camp" (not through
// internal/camp - the sentinel only ever reads a git worktree by path, it
// never acquires one) whose branch already has a real commit ahead of its
// base ("main") - the strong completion signal internal/camp.HasNewCommits
// looks for. Used by tests where the mission genuinely finished.
func newCommittedMissionCamp(t *testing.T) (campPath, base string) {
	t.Helper()
	dir := t.TempDir()
	runGitT(t, dir, "init", "-q")
	runGitT(t, dir, "symbolic-ref", "HEAD", "refs/heads/main")
	writeAndCommit(t, dir, "README.md", "hi\n", "initial commit")
	runGitT(t, dir, "checkout", "-q", "-b", "vexillum/task")
	writeAndCommit(t, dir, "output.txt", "soldier's work\n", "soldier's work")
	return dir, "main"
}

// newEmptyMissionCamp is newCommittedMissionCamp's counterpart: a real git
// worktree whose branch has never diverged from its base - no strong
// completion signal at all. Used by tests where the mission hasn't
// actually delivered anything yet.
func newEmptyMissionCamp(t *testing.T) (campPath, base string) {
	t.Helper()
	dir := t.TempDir()
	runGitT(t, dir, "init", "-q")
	runGitT(t, dir, "symbolic-ref", "HEAD", "refs/heads/main")
	writeAndCommit(t, dir, "README.md", "hi\n", "initial commit")
	runGitT(t, dir, "checkout", "-q", "-b", "vexillum/task")
	return dir, "main"
}

// newRunningTask backdates UpdatedAt well past Tick's settle-race grace
// period, so tests exercising a real transition aren't accidentally
// testing the grace period instead - see
// TestTick_SkipsTasksWithinSettleGracePeriod for that. Its camp already
// carries a real commit ahead of base (newCommittedMissionCamp), since
// most tests using this helper exist to exercise wake/transition
// mechanics, not internal/sentinel's own strong-completion-signal gate
// (which has its own dedicated tests) - without a real signal, every one
// of those tests would get stuck in the ambiguous-idle path instead of
// ever settling.
func newRunningTask(t *testing.T, projectRoot, agentName string) state.Task {
	t.Helper()
	task, err := state.New(state.KindMission, "do the thing")
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	task.Status = state.StatusRunning
	task.HerdrAgentName = agentName
	task.CampPath, task.CampBase = newCommittedMissionCamp(t)
	task.UpdatedAt = time.Now().Add(-1 * time.Minute)
	task.PromptSubmittedAt = task.UpdatedAt
	if err := state.Save(projectRoot, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	leaseCamp(t, projectRoot, task.ID)
	return task
}

// newRunningScoutTask mirrors newRunningTask but for a scout - the only
// kind that ever gets a report detected (internal/report's package doc).
func newRunningScoutTask(t *testing.T, projectRoot, agentName string) state.Task {
	t.Helper()
	task, err := state.New(state.KindScout, "look into it")
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	task.Status = state.StatusRunning
	task.HerdrAgentName = agentName
	task.UpdatedAt = time.Now().Add(-1 * time.Minute)
	task.PromptSubmittedAt = task.UpdatedAt
	if err := state.Save(projectRoot, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	return task
}

// A scout task that settles to done, with its report file already
// written by the time Tick checks, gets that report path recorded on the
// wake - the sentinel's "detection", riding the existing tick rather than
// a new channel.
func TestTick_RecordsReportPathWhenScoutSettlesWithReport(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningScoutTask(t, proj, "vx-look-into-it")

	if err := os.MkdirAll(report.Dir(proj), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(report.Path(proj, "vx-look-into-it", task.ID), []byte("# findings\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-look-into-it": "done"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("expected 1 wake, got %d", len(wakes))
	}
	want := report.Path(proj, "vx-look-into-it", task.ID)
	if wakes[0].ReportPath != want {
		t.Errorf("expected wake.ReportPath = %q, got %q", want, wakes[0].ReportPath)
	}
}

// A scout task that goes idle without ever writing a report is not
// trusted as done - no report means no strong completion signal, so the
// sentinel treats the idle turn as ambiguous (internal/pause's package
// doc) rather than inventing a settle for it. The first observation just
// records the ambiguity, with no wake yet - see
// TestTick_IdleWithoutSignalOrPausePastConfirmWindowBecomesUnconfirmed
// for what happens if this persists.
func TestTick_ScoutWithoutReportIsNotMarkedDoneImmediately(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningScoutTask(t, proj, "vx-look-into-it")

	client := &fakeHerdr{statuses: map[string]string{"vx-look-into-it": "done"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected no wake on the first idle-without-report observation, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running, got %s", persisted.Status)
	}
	if persisted.IdleUnconfirmedSince.IsZero() {
		t.Error("expected IdleUnconfirmedSince to be recorded")
	}
}

// A mission that settles to done never gets a ReportPath, even if a file
// happens to sit at the path a scout of the same agent name would have
// used - missions never have a report (internal/report's package doc).
func TestTick_NoReportPathForMission(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	if err := os.MkdirAll(report.Dir(proj), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(report.Path(proj, "vx-do-the-thing", task.ID), []byte("# not a scout\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "done"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("expected 1 wake, got %d", len(wakes))
	}
	if wakes[0].ReportPath != "" {
		t.Errorf("expected an empty ReportPath for a mission, got %q", wakes[0].ReportPath)
	}
}

// A scout that settles to blocked (not done) never gets a ReportPath even
// with a report file already present - only a real Done settlement counts.
func TestTick_NoReportPathWhenScoutSettlesBlocked(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningScoutTask(t, proj, "vx-look-into-it")

	if err := os.MkdirAll(report.Dir(proj), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(report.Path(proj, "vx-look-into-it", task.ID), []byte("# partial\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-look-into-it": "blocked"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("expected 1 wake, got %d", len(wakes))
	}
	if wakes[0].ReportPath != "" {
		t.Errorf("expected an empty ReportPath for a blocked scout, got %q", wakes[0].ReportPath)
	}
}

// A running task whose live herdr status settled to done gets its
// persisted status updated and a wake recorded.
func TestTick_RecordsWakeOnTransition(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "done"}}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("expected 1 wake, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusDone {
		t.Errorf("expected persisted status done, got %s", persisted.Status)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 || wakes[0].TaskID != task.ID || wakes[0].NewStatus != state.StatusDone {
		t.Errorf("expected one drained wake for %s -> done, got %+v", task.ID, wakes)
	}
}

// A task that settles captures its final transcript, since dispatch's
// own quick-settle probe (internal/soldier.RunInHerdr) usually returns
// long before real work finishes - the sentinel is now the one that
// reads it.
func TestTick_CapturesOutputOnTransition(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	client := &fakeHerdr{
		statuses:   map[string]string{"vx-do-the-thing": "done"},
		readOutput: "soldier: all done, opened PR #4",
	}

	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Output != "soldier: all done, opened PR #4" {
		t.Errorf("expected captured output, got %q", persisted.Output)
	}
}

// A task that settles Blocked gets a structured Decision extracted from
// its transcript in the same tick, persisted right alongside the status
// change - so the open question survives even if the herdr pane is lost
// before anyone reads the raw transcript.
func TestTick_ExtractsDecisionOnBlockedTransition(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	client := &fakeHerdr{
		statuses:   map[string]string{"vx-do-the-thing": "blocked"},
		readOutput: "Which cloud provider should this deploy to?\n\n1. AWS\n2. GCP\n",
	}

	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Decision == nil {
		t.Fatal("expected a decision to be extracted for the blocked task")
	}
	if persisted.Decision.Question != "Which cloud provider should this deploy to?" {
		t.Errorf("Decision.Question = %q", persisted.Decision.Question)
	}
	if len(persisted.Decision.Options) != 2 {
		t.Errorf("Decision.Options = %v, want 2 options", persisted.Decision.Options)
	}
}

// A just-submitted task (UpdatedAt still fresh) is never acted on, even
// if its live status already reads as settled - the exact race caught
// live: the sentinel auto-starts right alongside dispatch, and herdr can
// briefly still report "idle" (not yet picked up the prompt) before an
// agent transitions to "working". Without this grace period, that
// stale idle gets misread as "already done".
func TestTick_SkipsTasksWithinSettleGracePeriod(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task, err := state.New(state.KindMission, "do the thing")
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	task.Status = state.StatusRunning
	task.HerdrAgentName = "vx-do-the-thing"
	// Deliberately NOT backdated - this is what a task looks like the
	// instant after RunInHerdr submits its prompt.
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected 0 wakes within the settle grace period, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running within the grace period, got %s", persisted.Status)
	}
}

// A task whose live status hasn't changed produces no wake.
func TestTick_NoWakeWithoutTransition(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	newRunningTask(t, proj, "vx-do-the-thing")

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected 0 wakes for an unchanged status, got %d", woke)
	}
}

// Drain only returns a wake once - a second drain with nothing new
// yields nothing.
func TestDrain_OnlySurfacesEachWakeOnce(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	newRunningTask(t, proj, "vx-do-the-thing")
	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "done"}}

	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	first, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain 1: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("expected 1 wake on first drain, got %d", len(first))
	}

	second, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain 2: %v", err)
	}
	if len(second) != 0 {
		t.Errorf("expected 0 wakes on second drain, got %d", len(second))
	}
}

// C1-07: Drain deletes a delivered wake's file outright, rather than
// rewriting it with some acked marker - a directory listing of pending
// wakes (wakes/) is never left holding files for wakes that already went
// out.
func TestDrain_DeletesTheWakeFileOnDelivery(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")
	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "done"}}

	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	wakeFile := filepath.Join(proj, "wakes", task.ID+".json")
	if _, err := os.Stat(wakeFile); err != nil {
		t.Fatalf("expected a wake file to exist before draining: %v", err)
	}

	if _, err := sentinel.Drain(proj); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if _, err := os.Stat(wakeFile); !os.IsNotExist(err) {
		t.Errorf("expected the wake file to be removed after Drain, stat error: %v", err)
	}
}

// Tasks that aren't running (pending/done/failed/blocked already) are
// never polled - only running tasks are actionable for the sentinel.
func TestTick_IgnoresNonRunningTasks(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task, err := state.New(state.KindScout, "look into it")
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	task.Status = state.StatusDone
	task.HerdrAgentName = "vx-look-into-it"
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-look-into-it": "blocked"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected 0 wakes for a non-running task, got %d", woke)
	}
}

// A transient AgentStatus read failure on one task doesn't fail the
// whole tick.
func TestTick_ToleratesTransientReadFailure(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	newRunningTask(t, proj, "vx-do-the-thing")

	client := &fakeHerdr{err: errFake{}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick should not fail on a transient read error: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected 0 wakes, got %d", woke)
	}
}

type errFake struct{}

func (errFake) Error() string { return "transient herdr read failure" }

// The first time Tick sees a task's agent as genuinely gone
// (agent_not_found, not a generic read error), it just records the
// moment - it doesn't interrupt the task yet, in case this is only a
// momentary blip.
func TestTick_FirstNotFoundJustMarksIt(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	client := &fakeHerdr{err: &herdr.APIError{Code: "agent_not_found", Message: "agent target vx-do-the-thing not found"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected 0 wakes on the first not-found observation, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running on the first observation, got %s", persisted.Status)
	}
	if persisted.AgentNotFoundSince.IsZero() {
		t.Error("expected AgentNotFoundSince to be recorded")
	}
}

// A second not-found observation still within the confirm window
// doesn't interrupt the task yet either.
func TestTick_NotFoundWithinConfirmWindowDoesNotInterrupt(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")
	task.AgentNotFoundSince = time.Now().Add(-3 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{err: &herdr.APIError{Code: "agent_not_found", Message: "agent target vx-do-the-thing not found"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected 0 wakes within the confirm window, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running within the confirm window, got %s", persisted.Status)
	}
}

// A task whose agent has been confirmed gone (not-found held true past
// the confirm window) is marked interrupted, and a wake is recorded for
// it - the fix for the restart-proof gap: an agent that's genuinely
// disappeared no longer leaves its task Running forever.
func TestTick_NotFoundPastConfirmWindowInterruptsTask(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")
	task.AgentNotFoundSince = time.Now().Add(-11 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{err: &herdr.APIError{Code: "agent_not_found", Message: "agent target vx-do-the-thing not found"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("expected 1 wake once the confirm window elapses, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusInterrupted {
		t.Errorf("expected status interrupted, got %s", persisted.Status)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 || wakes[0].TaskID != task.ID || wakes[0].NewStatus != state.StatusInterrupted {
		t.Errorf("expected one drained wake for %s -> interrupted, got %+v", task.ID, wakes)
	}
}

// scriptedHerdr answers successive transcript reads from reads, repeating the
// last one once they run out, like a pane that is still painting when herdr
// already reports it idle. A nil entry in errs makes that read succeed.
type scriptedHerdr struct {
	*fakeHerdr
	reads []string
	errs  []error
	calls int
}

func (s *scriptedHerdr) AgentRead(name string, lines int) (string, error) {
	i := min(s.calls, len(s.reads)-1)
	s.calls++
	if i < len(s.errs) && s.errs[i] != nil {
		return "", s.errs[i]
	}
	return s.reads[i], nil
}

const lateFinalReport = "FINAL REPORT: changed a.txt, tests pass"

// herdr says idle while the pane is still painting the soldier's last
// message: the first read lacks the final report. The sentinel must not save
// that read as the task's output; it keeps reading until the pane holds still.
func TestTick_SavesTheFinalReportThatPaintedAfterIdle(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	painted := "soldier: committed the change\n" + lateFinalReport
	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{"soldier: committed the change\n", painted, painted},
	}
	woke, err := sentinel.Tick(home, client)
	if err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusDone {
		t.Fatalf("expected done, got %s", got.Status)
	}
	if got.Output != painted {
		t.Errorf("expected the settled transcript with the final report, got %q", got.Output)
	}
}

// A pane that never stops changing cannot hold the wake back for good: the
// task settles after a bounded number of reads, and Output says the final
// report may be missing so the gap is visible.
func TestTick_SettlesWithANoteWhenThePaneNeverHoldsStill(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{"a", "ab", "abc", "abcd", "abcde", "abcdef"},
	}
	woke, err := sentinel.Tick(home, client)
	if err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}
	if client.calls < 3 || client.calls > 8 {
		t.Errorf("expected a bounded number of reads, got %d", client.calls)
	}

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusDone {
		t.Fatalf("expected done, got %s", got.Status)
	}
	if !strings.HasPrefix(got.Output, "abcde") || !strings.Contains(got.Output, "still changing") || !strings.Contains(got.Output, "vx prompt") {
		t.Errorf("expected the last read followed by a note that the report may be missing, got %q", got.Output)
	}
}

// When the pane cannot be read at all the task still settles, but the stale
// output is flagged instead of passing for the soldier's final report.
func TestTick_SettlesWithANoteWhenThePaneCannotBeRead(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")
	task.Output = "earlier output"
	if err := state.Save(proj, task); err != nil {
		t.Fatal(err)
	}

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{""},
		errs:      []error{fmt.Errorf("herdr hiccup")},
	}
	woke, err := sentinel.Tick(home, client)
	if err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusDone || !strings.HasPrefix(got.Output, "earlier output") || !strings.Contains(got.Output, "could not be read") {
		t.Errorf("expected done with the unread note after the old output, got %s %q", got.Status, got.Output)
	}
}

// The same wait covers a question that only paints after idle: a
// needs-decision line missing from the first read still blocks the task.
func TestTick_NeedsDecisionLinePaintedAfterIdleStillBlocks(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	asked := "I've looked into it.\n\nneeds-decision: should this use Postgres or SQLite?\n"
	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{"I've looked into it.\n", asked, asked},
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusBlocked || got.Decision == nil || !strings.Contains(got.Decision.Question, "Postgres or SQLite") {
		t.Errorf("expected blocked on the late question, got %s %+v", got.Status, got.Decision)
	}
}

const (
	// What Claude Code shows when its turn is over but a background job it
	// started is not: the pane is idle for herdr, yet the soldier will write
	// its real report once the job completes.
	turnWithBackgroundJob = "⏺ waiting for background job\n\n✻ Brewed for 6s · done 3:37 PM · 1 shell still running\n\n❯\n"
	finalTurnReport       = turnWithBackgroundJob + "⏺ Background command completed\n\n⏺ FINAL REPORT: committed d.txt\n\n✻ Sautéed for 3s · done 3:38 PM\n\n❯\n"
)

// The bug as a user hit it: a mission committed, then its turn ended with a
// background job still running. herdr says idle and the commit is a strong
// completion signal, but the report has not been written, so the sentinel must
// keep the task running and wake nobody.
func TestTick_TurnEndingOnBackgroundWorkIsNotDone(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newCommittedMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{turnWithBackgroundJob},
	}
	for range 2 {
		woke, err := sentinel.Tick(home, client)
		if err != nil || woke != 0 {
			t.Fatalf("Tick: woke=%d err=%v, want no wake while the job runs", woke, err)
		}
	}

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusRunning {
		t.Fatalf("expected running while background work is pending, got %s", got.Status)
	}
	if got.IdleUnconfirmedSince.IsZero() {
		t.Error("expected the first held tick to stamp when the wait began")
	}
}

// Once the job completes and the soldier writes its report, the next idle
// settles the task done with the whole report in Output.
func TestTick_SavesTheReportWrittenAfterBackgroundWork(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newCommittedMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-time.Minute)
	if err := state.Save(proj, task); err != nil {
		t.Fatal(err)
	}

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{finalTurnReport},
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusDone || got.Output != finalTurnReport {
		t.Errorf("expected done with the final report, got %s %q", got.Status, got.Output)
	}
	if !got.IdleUnconfirmedSince.IsZero() {
		t.Error("expected the wait mark cleared once the task settled")
	}
}

// A job that never completes (a dev server left running) cannot keep a
// finished task from being reported: past the bound it is reported, but as
// unconfirmed, not done - nothing proved the turn was over - and the output
// says the final report may not exist yet.
func TestTick_BackgroundWorkThatNeverEndsSettlesUnconfirmedWithANote(t *testing.T) {
	defer sentinel.SetBackgroundWorkMaxWait(time.Minute)()
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newCommittedMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-2 * time.Minute)
	if err := state.Save(proj, task); err != nil {
		t.Fatal(err)
	}

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{turnWithBackgroundJob},
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusUnconfirmed {
		t.Fatalf("expected unconfirmed after the bound, got %s", got.Status)
	}
	if !strings.HasPrefix(got.Output, turnWithBackgroundJob) || !strings.Contains(got.Output, "1 shell still running") ||
		!strings.Contains(got.Output, "unconfirmed, not done") || !strings.Contains(got.Output, "vx prompt") {
		t.Errorf("expected the transcript followed by a note about the pending job, got %q", got.Output)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil || len(wakes) != 1 || wakes[0].NewStatus != state.StatusUnconfirmed {
		t.Errorf("expected one wake for running -> unconfirmed, got %+v err=%v", wakes, err)
	}
}

// A test suite that runs for longer than the old ten minute bound is still
// the soldier working: the default wait must outlast it.
func TestTick_BackgroundWorkIsHeldPastTenMinutes(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newCommittedMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-15 * time.Minute)
	if err := state.Save(proj, task); err != nil {
		t.Fatal(err)
	}

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{turnWithBackgroundJob},
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 0 {
		t.Fatalf("Tick: woke=%d err=%v, want no wake 15 minutes into a running job", woke, err)
	}
	if got, err := state.Load(proj, task.ID); err != nil || got.Status != state.StatusRunning {
		t.Fatalf("expected running, got %s err=%v", got.Status, err)
	}
}

const (
	// What Claude Code paints while the soldier sits in a long tool call, for
	// example a test suite that prints nothing for minutes: the running
	// tool's line and the spinner line with its timer. herdr's screen
	// classification can still read such a pane as idle.
	paneMidTestRun = "⏺ Bash(go test ./...)\n  ⎿  Running… (3m 12s)\n\n· Tomfoolering… (5m 30s · ↓ 34.2k tokens · still thinking with high effort)\n\n" +
		"───────────────\n❯\n───────────────\n  Sonnet 5.5 | Context: 20% used of 1M\n  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"
	paneTestRunFinished = paneMidTestRun + "\n⏺ ok, all packages pass\n\n⏺ FINAL REPORT: committed d.txt\n\n✻ Sautéed for 6m 2s · done 3:38 PM\n\n❯\n"
)

// The false done as users hit it: a mission committed early, then ran a long
// test, and herdr read the pane as idle. The commit is a strong completion
// signal, but the pane still shows the turn being worked, so the sentinel
// must keep the task running and wake nobody.
func TestTick_PaneStillShowingATurnInProgressIsNotDone(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newCommittedMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{paneMidTestRun},
	}
	for range 3 {
		if woke, err := sentinel.Tick(home, client); err != nil || woke != 0 {
			t.Fatalf("Tick: woke=%d err=%v, want no wake while the test run goes on", woke, err)
		}
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusRunning {
		t.Fatalf("expected running while the pane shows a turn in progress, got %s", got.Status)
	}
}

// The same for a scout whose report file exists from an earlier step.
func TestTick_ScoutWithReportButTurnInProgressIsNotDone(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningScoutTask(t, proj, "vx-look-around")
	if err := os.MkdirAll(filepath.Dir(report.Path(proj, "vx-look-around", task.ID)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(report.Path(proj, "vx-look-around", task.ID), []byte("draft"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-look-around": "idle"}},
		reads:     []string{"⏺ Read(a.go)\n\n✢ Cogitating… (45s · ↓ 1.2k tokens)\n\n❯\n"},
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 0 {
		t.Fatalf("Tick: woke=%d err=%v, want no wake while the turn goes on", woke, err)
	}
}

// Once the run ends and the turn summary replaces the spinner, the next idle
// settles the task done with the whole report in Output.
func TestTick_SavesTheReportWrittenAfterATurnInProgress(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newCommittedMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-time.Minute)
	if err := state.Save(proj, task); err != nil {
		t.Fatal(err)
	}

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{paneTestRunFinished},
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusDone || got.Output != paneTestRunFinished {
		t.Errorf("expected done with the final report, got %s %q", got.Status, got.Output)
	}
}

// A pane stuck on a spinner line for good (herdr idle all along) is not held
// forever either: past the bound it is reported unconfirmed.
func TestTick_TurnInProgressThatNeverEndsSettlesUnconfirmed(t *testing.T) {
	defer sentinel.SetBackgroundWorkMaxWait(time.Minute)()
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newCommittedMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-2 * time.Minute)
	if err := state.Save(proj, task); err != nil {
		t.Fatal(err)
	}

	client := &scriptedHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}},
		reads:     []string{paneMidTestRun},
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != state.StatusUnconfirmed || !strings.Contains(got.Output, "still shows a turn in progress") {
		t.Errorf("expected unconfirmed with a note, got %s %q", got.Status, got.Output)
	}
}

// movingHerdr runs onStatus inside every AgentStatus call, the moment a
// command like vx land can move a task while the sentinel is mid-tick,
// working from the task list it read before.
type movingHerdr struct {
	*fakeHerdr
	onStatus func()
}

func (m *movingHerdr) AgentStatus(name string) (string, error) {
	if m.onStatus != nil {
		m.onStatus()
	}
	return m.fakeHerdr.AgentStatus(name)
}

// A task that vx land recorded done while the sentinel was reading its
// agent must stay done: the sentinel's snapshot says running and the pane
// was just closed by the strike, but writing that back would mark a landed
// mission interrupted.
func TestTick_DoesNotInterruptATaskMovedOnDiskDuringTheTick(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")
	task.AgentNotFoundSince = time.Now().Add(-11 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	landed := task
	landed.Status = state.StatusDone
	client := &movingHerdr{
		fakeHerdr: &fakeHerdr{err: &herdr.APIError{Code: "agent_not_found", Message: "gone"}},
		onStatus: func() {
			if err := state.Save(proj, landed); err != nil {
				t.Errorf("state.Save: %v", err)
			}
		},
	}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected no wake for a task that moved on disk, got %d", woke)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != state.StatusDone {
		t.Errorf("expected the on-disk status done to win, got %s", got.Status)
	}
	if wakes, err := sentinel.Drain(proj); err != nil || len(wakes) != 0 {
		t.Errorf("expected no wake recorded, got %+v err=%v", wakes, err)
	}
}

// The same guard on the settle path: a snapshot that reads the agent as
// idle must not turn a task the commander already moved into a fresh
// done transition with a wake.
func TestTick_DoesNotSettleATaskMovedOnDiskDuringTheTick(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	struck := task
	struck.Status = state.StatusStruck
	client := &movingHerdr{
		fakeHerdr: &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "done"}},
		onStatus: func() {
			if err := state.Save(proj, struck); err != nil {
				t.Errorf("state.Save: %v", err)
			}
		},
	}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected no wake, got %d", woke)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != state.StatusStruck {
		t.Errorf("expected the on-disk status struck to win, got %s", got.Status)
	}
}

// Fault isolation: three tasks in one Tick
// call - one settles normally, one has its agent confirmed gone
// (interrupted), one is still genuinely running - none of that interferes
// with any of the others. Matches a live test: three real parallel
// `vx dispatch` missions, one pane killed on purpose, the other two
// landed clean while the killed one interrupted independently.
func TestTick_OneFailingTaskDoesNotAffectItsSiblings(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	settled := newRunningTask(t, proj, "vx-settles-fine")
	failing := newRunningTask(t, proj, "vx-agent-is-gone")
	failing.AgentNotFoundSince = time.Now().Add(-11 * time.Second)
	if err := state.Save(proj, failing); err != nil {
		t.Fatalf("state.Save (failing): %v", err)
	}
	stillRunning := newRunningTask(t, proj, "vx-still-working")

	client := &fakeHerdr{
		statuses: map[string]string{
			"vx-settles-fine":  "done",
			"vx-still-working": "working",
		},
		errFor: map[string]error{
			"vx-agent-is-gone": &herdr.APIError{Code: "agent_not_found", Message: "agent target vx-agent-is-gone not found"},
		},
	}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 2 {
		t.Fatalf("expected 2 wakes (settled + interrupted; still-working produces none), got %d", woke)
	}

	gotSettled, err := state.Load(proj, settled.ID)
	if err != nil {
		t.Fatalf("Load settled: %v", err)
	}
	if gotSettled.Status != state.StatusDone {
		t.Errorf("expected the settled task to be done, got %s", gotSettled.Status)
	}

	gotFailing, err := state.Load(proj, failing.ID)
	if err != nil {
		t.Fatalf("Load failing: %v", err)
	}
	if gotFailing.Status != state.StatusInterrupted {
		t.Errorf("expected the failing task to be interrupted, got %s", gotFailing.Status)
	}

	gotStillRunning, err := state.Load(proj, stillRunning.ID)
	if err != nil {
		t.Fatalf("Load stillRunning: %v", err)
	}
	if gotStillRunning.Status != state.StatusRunning {
		t.Errorf("expected the still-working task to remain running, got %s", gotStillRunning.Status)
	}
}

// A prior not-found mark is cleared once the agent resolves fine again -
// a blip, not a real teardown - so a later genuine disappearance starts
// its own fresh confirmation window rather than interrupting instantly.
func TestTick_RecoveringFromNotFoundClearsTheMark(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")
	task.AgentNotFoundSince = time.Now().Add(-3 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !persisted.AgentNotFoundSince.IsZero() {
		t.Error("expected AgentNotFoundSince to be cleared after the agent resolved fine again")
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running, got %s", persisted.Status)
	}
}

// newRunningMissionTaskWithCamp mirrors newRunningTask but lets the
// caller control the camp's completion signal directly (campPath/base),
// for tests exercising internal/sentinel's own strong-signal and
// declared-pause logic rather than plain wake/transition mechanics.
func newRunningMissionTaskWithCamp(t *testing.T, projectRoot, agentName, campPath, base string) state.Task {
	t.Helper()
	task, err := state.New(state.KindMission, "do the thing")
	if err != nil {
		t.Fatalf("state.New: %v", err)
	}
	task.Status = state.StatusRunning
	task.HerdrAgentName = agentName
	task.CampPath = campPath
	task.CampBase = base
	task.UpdatedAt = time.Now().Add(-1 * time.Minute)
	task.PromptSubmittedAt = task.UpdatedAt
	if err := state.Save(projectRoot, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	leaseCamp(t, projectRoot, task.ID)
	return task
}

func writePauseFile(t *testing.T, proj, agentName, content string) {
	t.Helper()
	if err := os.MkdirAll(pause.Dir(proj), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(pause.Path(proj, agentName), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// The motivating bug, scenario (a): a mission that declared a pause
// before going idle (a background job it started, still in flight) is
// never marked done just because its turn went idle - internal/pause's
// whole reason for existing.
func TestTick_DeclaredPauseKeepsMissionRunning(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	writePauseFile(t, proj, "vx-do-the-thing", "paused: waiting on my own e2e validation run\nuntil: the run finishes\n")

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected no wake while a declared pause is active, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running while paused, got %s", persisted.Status)
	}
}

// Scenario (b): a mission that genuinely finished - a real commit ahead
// of its camp's base - is marked done as soon as its turn goes idle, same
// as before this package required corroboration.
func TestTick_MissionWithNewCommitSettlesDone(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newCommittedMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "done"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("expected 1 wake, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusDone {
		t.Errorf("expected status done, got %s", persisted.Status)
	}
}

// Scenario (c), first observation: a mission that goes idle with no
// declared pause and no commit ahead of base is not marked done - the
// sentinel records the ambiguity instead, mirroring
// TestTick_FirstNotFoundJustMarksIt.
func TestTick_IdleWithoutSignalOrPauseFirstObservationStaysRunning(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected no wake on the first ambiguous-idle observation, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running, got %s", persisted.Status)
	}
	if persisted.IdleUnconfirmedSince.IsZero() {
		t.Error("expected IdleUnconfirmedSince to be recorded")
	}
}

// A second ambiguous-idle observation still within the confirm window
// doesn't mark the task unconfirmed yet either - mirrors
// TestTick_NotFoundWithinConfirmWindowDoesNotInterrupt.
func TestTick_IdleWithoutSignalOrPauseWithinConfirmWindowStaysRunning(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-5 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("expected no wake within the confirm window, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running within the confirm window, got %s", persisted.Status)
	}
}

// Scenario (c), confirmed: once the ambiguity has held true past the
// confirm window, the task is marked unconfirmed (never done) and a wake
// is recorded - the actual fix for the motivating bug: an idle turn with
// no proof either way no longer gets a free pass to "done". Mirrors
// TestTick_NotFoundPastConfirmWindowInterruptsTask.
func TestTick_IdleWithoutSignalOrPausePastConfirmWindowBecomesUnconfirmed(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-31 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("expected 1 wake once the confirm window elapses, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusUnconfirmed {
		t.Errorf("expected status unconfirmed, got %s", persisted.Status)
	}
	if persisted.Status == state.StatusDone {
		t.Error("an unproven idle turn must never be marked done")
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 || wakes[0].TaskID != task.ID || wakes[0].NewStatus != state.StatusUnconfirmed {
		t.Errorf("expected one drained wake for %s -> unconfirmed, got %+v", task.ID, wakes)
	}
}

// A declared pause written after the ambiguity was first observed still
// rescues the task: the mark is cleared and the turn is treated as a
// known wait on the very next tick, instead of racing toward unconfirmed -
// a soldier can legitimately declare its pause a little after its turn
// actually goes idle (the same kind of landing race internal/report's own
// doc comment calls out for a report file).
func TestTick_LatePauseClearsIdleUnconfirmedMark(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-5 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	writePauseFile(t, proj, "vx-do-the-thing", "paused: waiting on my own e2e validation run\n")

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !persisted.IdleUnconfirmedSince.IsZero() {
		t.Error("expected IdleUnconfirmedSince to be cleared once a declared pause is found")
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("expected status to remain running, got %s", persisted.Status)
	}
}

// A pause file older than pause.ValidityWindow is no longer trusted - the
// ambiguous-idle handling takes over as if no pause had ever been
// declared, so a soldier that got genuinely stuck after a stale pause
// still eventually surfaces to the commander.
func TestTick_StalePauseDoesNotBlockUnconfirmedEscalation(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-31 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	writePauseFile(t, proj, "vx-do-the-thing", "paused: waiting on my own e2e validation run\n")
	stale := time.Now().Add(-pause.ValidityWindow - time.Minute)
	if err := os.Chtimes(pause.Path(proj, "vx-do-the-thing"), stale, stale); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("expected the stale pause to be ignored and the task escalated, got %d wakes", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusUnconfirmed {
		t.Errorf("expected status unconfirmed, got %s", persisted.Status)
	}
}

// The motivating failure (mission c2fe27a0b4ebaa39): a soldier declares a
// pause and ends its turn on a background job, wakes when the job finishes,
// deletes its own pause file and ends its turn again with no commit and no
// report. The sentinel marks it unconfirmed, and the wake must say that
// itself - a pause existed and is gone, the pane is idle, nothing was
// delivered - and carry the pane read taken at settle time, so the commander
// is not pushed to read a pane by hand (a read that can be stale).
func TestTick_UnconfirmedAfterPauseRemovedExplainsItself(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	writePauseFile(t, proj, "vx-do-the-thing", "paused: waiting on my own final run\n")

	// Tick 1: idle on a background job with the pause declared. Held, no wake.
	client := &fakeHerdr{
		statuses:   map[string]string{"vx-do-the-thing": "idle"},
		readOutput: "final baseline run is still going\n\n✻ Sautéed for 3s · 1 shell still running\n",
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 0 {
		t.Fatalf("Tick 1 = %d, %v; want a silent hold", woke, err)
	}

	// The soldier wakes, removes the pause and ends its turn with nothing
	// delivered. The idle mark from the hold is old by now.
	if err := os.Remove(pause.Path(proj, "vx-do-the-thing")); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := state.Update(proj, task.ID, func(current *state.Task) (bool, error) {
		current.IdleUnconfirmedSince = time.Now().Add(-6 * time.Minute)
		return true, nil
	}); err != nil {
		t.Fatalf("state.Update: %v", err)
	}
	finalMessage := "Nothing is committed. The benchmark output is at final.md.\n\n✻ Sautéed for 31s\n"
	client.readOutput = finalMessage

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick 2: %v", err)
	}
	if woke != 1 {
		t.Fatalf("Tick 2 woke %d, want 1", woke)
	}
	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusUnconfirmed {
		t.Fatalf("status = %s, want unconfirmed", persisted.Status)
	}
	if !strings.Contains(persisted.Output, "Nothing is committed") {
		t.Errorf("Output lacks the pane read taken at settle time:\n%s", persisted.Output)
	}
	for _, want := range []string{"pause", "removed", "idle", "no new commit", "stopped without delivering", "vx prompt", "pane read"} {
		if !strings.Contains(persisted.Output, want) {
			t.Errorf("Output lacks %q:\n%s", want, persisted.Output)
		}
	}
}

// The pause mark is cleared once the task settles, so a later unconfirmed
// (after a re-prompt) is not described as a pause that "went away" again.
func TestTick_UnconfirmedAfterPauseClearsPauseSeenMark(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.PauseSeenAt = time.Now().Add(-10 * time.Minute)
	task.IdleUnconfirmedSince = time.Now().Add(-31 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}, readOutput: "all done, nothing committed\n"}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
		t.Fatalf("Tick = %d, %v; want 1 wake", woke, err)
	}
	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !persisted.PauseSeenAt.IsZero() {
		t.Errorf("PauseSeenAt = %v, want cleared once settled", persisted.PauseSeenAt)
	}
}

// A pause that is still valid keeps the task running and leaves its mark, so
// the explanation survives the pause file being removed later.
func TestTick_ActivePauseRecordsPauseSeenMark(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	writePauseFile(t, proj, "vx-do-the-thing", "paused: waiting on my own run\n")

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 0 {
		t.Fatalf("Tick = %d, %v; want no wake", woke, err)
	}
	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.PauseSeenAt.IsZero() {
		t.Error("expected PauseSeenAt to be recorded while the pause is valid")
	}
	if persisted.Status != state.StatusRunning {
		t.Errorf("status = %s, want running", persisted.Status)
	}
}

// An unconfirmed task that never declared a pause keeps saying so, and names
// how to verify liveness without a pane read. A scout's missing deliverable is
// a report, not a commit.
func TestTick_UnconfirmedWithoutPauseNamesTheVerificationSteps(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-scout-it")
	task.Kind = state.KindScout
	task.IdleUnconfirmedSince = time.Now().Add(-31 * time.Second)
	task.PromptSubmittedAt = time.Now().Add(-time.Minute)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-scout-it": "idle"}, readOutput: "I looked around.\n"}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
		t.Fatalf("Tick = %d, %v; want 1 wake", woke, err)
	}
	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, want := range []string{"I looked around.", "no declared pause", "no report written", "herdr pane list", "status", "stale"} {
		if !strings.Contains(persisted.Output, want) {
			t.Errorf("Output lacks %q:\n%s", want, persisted.Output)
		}
	}
	if strings.Contains(persisted.Output, "stopped without delivering") {
		t.Errorf("a task that never paused must not be described as waking from a pause:\n%s", persisted.Output)
	}
}

// C1-08: Tick sweeps every project namespaced under vexillumHome, not
// just one - a wake recorded for a task in project A must never leak
// into project B's own wakes/, and vice versa. This is the core guarantee
// the whole namespacing change exists for: two projects open at once no
// longer share tasks/ or wakes/.
func TestTick_SweepsEveryProjectAndKeepsWakesIsolated(t *testing.T) {
	home := t.TempDir()
	projA := projectRoot(home, "proj-a")
	projB := projectRoot(home, "proj-b")

	taskA := newRunningTask(t, projA, "vx-task-a")
	taskB := newRunningTask(t, projB, "vx-task-b")

	client := &fakeHerdr{statuses: map[string]string{
		"vx-task-a": "done",
		"vx-task-b": "done",
	}}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 2 {
		t.Fatalf("expected 2 wakes across both projects, got %d", woke)
	}

	wakesA, err := sentinel.Drain(projA)
	if err != nil {
		t.Fatalf("Drain(A): %v", err)
	}
	if len(wakesA) != 1 || wakesA[0].TaskID != taskA.ID {
		t.Errorf("expected project A's drain to contain only task A, got %+v", wakesA)
	}

	wakesB, err := sentinel.Drain(projB)
	if err != nil {
		t.Fatalf("Drain(B): %v", err)
	}
	if len(wakesB) != 1 || wakesB[0].TaskID != taskB.ID {
		t.Errorf("expected project B's drain to contain only task B, got %+v", wakesB)
	}
}

// Sanity: Drain on a project with no wakes yet returns an empty slice,
// not an error.
func TestDrain_EmptyWhenNoWakesDir(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 0 {
		t.Errorf("expected no wakes, got %d", len(wakes))
	}
}

// AcquireLock refuses a second lock while this process (a real, live
// pid - our own) holds it, and the released lock can be re-acquired.
// Global - keyed directly off vexillumHome, not a project root: one
// sentinel per machine, not one per project.
func TestAcquireLock_RefusesSecondWhileHeld(t *testing.T) {
	home := t.TempDir()

	release, err := sentinel.AcquireLock(home)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}

	if _, err := sentinel.AcquireLock(home); err == nil {
		t.Fatal("expected a second AcquireLock to refuse while the first is held")
	}

	release()

	release2, err := sentinel.AcquireLock(home)
	if err != nil {
		t.Fatalf("AcquireLock after release: %v", err)
	}
	release2()
}

// Regression test for the read-then-write race: many goroutines racing
// AcquireLock against the same fresh home must yield exactly one winner,
// never more - the atomic link-based claim in claimLock must not degrade
// back into a check-then-write race under concurrency.
func TestAcquireLock_ConcurrentCallsYieldExactlyOneWinner(t *testing.T) {
	home := t.TempDir()

	const n = 50
	var wg sync.WaitGroup
	results := make(chan func(), n)
	errs := make(chan error, n)

	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			release, err := sentinel.AcquireLock(home)
			if err != nil {
				errs <- err
				return
			}
			results <- release
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)

	var winners []func()
	for release := range results {
		winners = append(winners, release)
	}
	if len(winners) != 1 {
		t.Fatalf("expected exactly 1 winner among %d concurrent AcquireLock calls, got %d", n, len(winners))
	}
	if len(errs) != n-1 {
		t.Fatalf("expected %d refusals, got %d", n-1, len(errs))
	}
	winners[0]()
}

// A lock file left behind by a process that's no longer running (a
// stale pid) is reclaimed instead of refusing forever.
func TestAcquireLock_ReclaimsStaleLock(t *testing.T) {
	home := t.TempDir()

	// A pid essentially guaranteed to be dead/unowned.
	const deadPID = 999999
	if err := os.WriteFile(filepath.Join(home, "sentinel.pid"), []byte(strconv.Itoa(deadPID)), 0o644); err != nil {
		t.Fatalf("writing stale lock: %v", err)
	}

	release, err := sentinel.AcquireLock(home)
	if err != nil {
		t.Fatalf("expected AcquireLock to reclaim a stale lock, got: %v", err)
	}
	release()
}

// IsRunning reflects a live lock without claiming it itself - dispatch
// uses this to decide whether to auto-start a sentinel.
func TestIsRunning(t *testing.T) {
	home := t.TempDir()

	if sentinel.IsRunning(home) {
		t.Error("expected IsRunning to be false with no lock file at all")
	}

	release, err := sentinel.AcquireLock(home)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	if !sentinel.IsRunning(home) {
		t.Error("expected IsRunning to be true while this process holds the lock")
	}

	release()
	if sentinel.IsRunning(home) {
		t.Error("expected IsRunning to be false after the lock was released")
	}
}

// A stale lock file (dead pid) reads as not running, same as
// AcquireLock's own reclaim logic.
func TestIsRunning_FalseForStaleLock(t *testing.T) {
	home := t.TempDir()
	const deadPID = 999999
	if err := os.WriteFile(filepath.Join(home, "sentinel.pid"), []byte(strconv.Itoa(deadPID)), 0o644); err != nil {
		t.Fatalf("writing stale lock: %v", err)
	}

	if sentinel.IsRunning(home) {
		t.Error("expected IsRunning to be false for a stale pid")
	}
}

// askUserQuestionCapture is a minimal, ANSI-free stand-in for a real
// --source visible --ansi capture of Claude Code's AskUserQuestion modal -
// ParseAskUserQuestionModal's anchors (the header's "☐ " prefix, the rule
// lines, the footer text) don't require color, so this is enough to
// exercise the modal-parser path through Tick without duplicating
// internal/soldier's own byte-exact capture fixture.
const askUserQuestionCapture = "──────────────────────────────\n" +
	" ☐ Cloud provider\n\n" +
	"Which cloud provider should this deploy to?\n\n" +
	"❯ 1. AWS\n    Amazon Web Services\n" +
	"  2. GCP\n    Google Cloud\n" +
	"  3. Type something.\n" +
	"──────────────────────────────\n" +
	"  4. Chat about this\n\n" +
	"Enter to select · ↑/↓ to navigate · Esc to cancel\n"

// A task that settles Blocked via herdr's own classifier tries the
// AskUserQuestion modal parser first, against a fresh visible capture - a
// real modal capture produces a modal-shaped Decision, not the prose
// heuristic's.
func TestTick_BlockedTransitionUsesModalParserWhenVisibleCaptureMatches(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")

	client := &fakeHerdr{
		statuses:          map[string]string{"vx-do-the-thing": "blocked"},
		readOutput:        "Which cloud provider should this deploy to?\n\n1. AWS\n2. GCP\n",
		readVisibleOutput: askUserQuestionCapture,
	}

	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Decision == nil || persisted.Decision.Kind != state.DecisionKindModal {
		t.Fatalf("expected a modal-shaped decision, got %+v", persisted.Decision)
	}
	want := []string{"AWS", "GCP", "Type something.", "Chat about this"}
	if len(persisted.Decision.Options) != len(want) {
		t.Fatalf("Options = %v, want %v", persisted.Decision.Options, want)
	}
}

// A pi soldier blocked per herdr is read as prose even when the visible pane
// would parse as Claude Code's selector: Pi has no such modal, so its
// decision is never one a digit key press could answer.
func TestTick_PiBlockedTransitionIsAlwaysProse(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")
	task.Harness = "pi"
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("Save: %v", err)
	}

	client := &fakeHerdr{
		statuses:          map[string]string{"vx-do-the-thing": "blocked"},
		readOutput:        "Which cloud provider should this deploy to?\n\n1. AWS\n2. GCP\n",
		readVisibleOutput: askUserQuestionCapture,
	}

	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusBlocked {
		t.Fatalf("status = %s, want blocked", persisted.Status)
	}
	if persisted.Decision == nil || persisted.Decision.Kind != state.DecisionKindProse {
		t.Fatalf("expected a prose-shaped decision for a pi soldier, got %+v", persisted.Decision)
	}
	if persisted.Decision.Question != "Which cloud provider should this deploy to?" {
		t.Errorf("Question = %q", persisted.Decision.Question)
	}
}

// A mission that goes idle/done but left a needs-decision: line in its
// fresh output is recorded Blocked, not Done - the only way a plain-prose
// question (no AskUserQuestion tool call) can reach StatusBlocked at all,
// since herdr's own classifier never catches it. Takes priority even over
// an otherwise-strong completion signal, since the soldier explicitly
// said it's still waiting on an answer.
func TestTick_NeedsDecisionLineForcesBlockedInsteadOfDone(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)

	client := &fakeHerdr{
		statuses:   map[string]string{"vx-do-the-thing": "done"},
		readOutput: "I've looked into it.\n\nneeds-decision: should this use Postgres or SQLite?\n",
	}

	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("expected 1 wake, got %d", woke)
	}

	persisted, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if persisted.Status != state.StatusBlocked {
		t.Errorf("expected status blocked, got %s", persisted.Status)
	}
	if persisted.Decision == nil || persisted.Decision.Question != "should this use Postgres or SQLite?" {
		t.Fatalf("expected the needs-decision question extracted, got %+v", persisted.Decision)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 || wakes[0].NewStatus != state.StatusBlocked {
		t.Errorf("expected one drained wake for %s -> blocked, got %+v", task.ID, wakes)
	}
}

// The false blocked as a user hit it: a mission committed and finished, and
// its last message carried a needs-decision line saying there is nothing to
// decide. That is a finished task, not a question for the general.
func TestTick_NeedsDecisionNoneDoesNotBlock(t *testing.T) {
	for _, line := range []string{"needs-decision: none", "needs-decision: none...", "needs-decision: n/a - all resolved"} {
		t.Run(line, func(t *testing.T) {
			home := t.TempDir()
			proj := projectRoot(home, "proj1")
			campPath, base := newCommittedMissionCamp(t)
			task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)

			client := &fakeHerdr{
				statuses:   map[string]string{"vx-do-the-thing": "idle"},
				readOutput: "Committed d.txt.\n\n" + line + "\n",
			}
			if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
				t.Fatalf("Tick: woke=%d err=%v", woke, err)
			}
			got, err := state.Load(proj, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != state.StatusDone || got.Decision != nil {
				t.Errorf("expected done with no decision, got %s %+v", got.Status, got.Decision)
			}
		})
	}
}

// leaseCamp writes the pool file a real camp.Acquire would leave under
// projectRoot, with one slot leased to taskID - the signal the sentinel
// uses to tell a finished soldier whose pane is still open from one whose
// camp was struck.
func leaseCamp(t *testing.T, projectRoot, taskID string) {
	t.Helper()
	dir := filepath.Join(projectRoot, "camps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("creating pool dir: %v", err)
	}
	poolPath := filepath.Join(dir, "pool.json")

	// Add to whatever is already leased, so several tasks of one project
	// can each hold a slot.
	var ids []string
	if data, err := os.ReadFile(poolPath); err == nil {
		var pool struct {
			Slots []struct {
				LeasedBy string `json:"leased_by"`
			} `json:"slots"`
		}
		if err := json.Unmarshal(data, &pool); err != nil {
			t.Fatalf("parsing pool: %v", err)
		}
		for _, s := range pool.Slots {
			ids = append(ids, s.LeasedBy)
		}
	}
	if slices.Contains(ids, taskID) {
		return
	}
	ids = append(ids, taskID)

	var slots []string
	for i, id := range ids {
		slots = append(slots, fmt.Sprintf(`{"number":%d,"branch":"vexillum/x%d","leased_by":%q}`, i+1, i+1, id))
	}
	pool := `{"schema_version":0,"slots":[` + strings.Join(slots, ",") + `]}`
	if err := os.WriteFile(poolPath, []byte(pool), 0o644); err != nil {
		t.Fatalf("writing pool: %v", err)
	}
}

// strikeCamp drops every lease under projectRoot, as striking each
// task's camp would.
func strikeCamp(t *testing.T, projectRoot string) {
	t.Helper()
	pool := filepath.Join(projectRoot, "camps", "pool.json")
	if err := os.WriteFile(pool, []byte(`{"schema_version":0,"slots":[]}`), 0o644); err != nil {
		t.Fatalf("writing pool: %v", err)
	}
}

// savedTask persists a task in the given status with a herdr agent name,
// backdated past the settle grace period.
func savedTask(t *testing.T, projectRoot string, status state.Status) state.Task {
	t.Helper()
	task := newRunningTask(t, projectRoot, "vx-do-the-thing")
	task.Status = status
	if err := state.Save(projectRoot, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	return task
}

// The bug: a soldier re-prompted after it settled never went back to
// running, so its second finish was not a transition and never woke the
// commander. Seeing the pane working again must reopen the task, and the
// next settle must then record a wake.
func TestTick_ReopensSettledTaskWhenItsAgentIsWorkingAgain(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := savedTask(t, proj, state.StatusDone)
	leaseCamp(t, proj, task.ID)

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 0 {
		t.Errorf("reopening must not record a wake, got %d", woke)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if got.Status != state.StatusRunning {
		t.Fatalf("expected the task reopened to running, got %s", got.Status)
	}
	if time.Since(got.UpdatedAt) > time.Minute {
		t.Errorf("expected a fresh UpdatedAt so the settle grace period applies, got %s", got.UpdatedAt)
	}

	// Still inside the grace period: a stale idle read must not settle it.
	client.statuses["vx-do-the-thing"] = "done"
	if woke, err = sentinel.Tick(home, client); err != nil || woke != 0 {
		t.Fatalf("expected no settle inside the grace period, woke=%d err=%v", woke, err)
	}

	// The soldier finishes: that is a transition again, with a wake.
	got.UpdatedAt = time.Now().Add(-time.Minute)
	if err := state.Save(proj, got); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	woke, err = sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("expected the second finish to record a wake, got %d", woke)
	}
	wakes, err := sentinel.Drain(proj)
	if err != nil || len(wakes) != 1 || wakes[0].OldStatus != state.StatusRunning || wakes[0].NewStatus != state.StatusDone {
		t.Fatalf("expected one running -> done wake, got %+v err=%v", wakes, err)
	}
}

// probeHook is a herdr whose AgentStatus runs a callback after the pane has
// answered "working", as a slow herdr call does while another command runs.
type probeHook struct {
	fakeHerdr
	during func()
}

func (p *probeHook) AgentStatus(name string) (string, error) {
	status, err := p.fakeHerdr.AgentStatus(name)
	if p.during != nil {
		during := p.during
		p.during = nil
		during()
	}
	return status, err
}

// The race: the sentinel saw a settled task whose pane was working and was
// about to reopen it, and "vx land" struck the camp (closing the pane) in
// the meantime. Reopening from the stale snapshot would leave a running
// record for a pane that is gone, which the sentinel then marks interrupted.
// The landed record must stay as it is.
func TestTick_ReopenYieldsToACampStruckDuringTheProbe(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := savedTask(t, proj, state.StatusDone)
	leaseCamp(t, proj, task.ID)

	client := &probeHook{
		fakeHerdr: fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}},
		during:    func() { strikeCamp(t, proj) },
	}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 0 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if got.Status != state.StatusDone {
		t.Fatalf("expected the struck task to stay done, got %s", got.Status)
	}
}

// The same guard against a record that moved: a task another command
// changed since the sentinel listed it is not reopened over that change.
func TestTick_ReopenYieldsToATaskMovedDuringTheProbe(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := savedTask(t, proj, state.StatusDone)
	leaseCamp(t, proj, task.ID)

	client := &probeHook{
		fakeHerdr: fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}},
		during: func() {
			moved := task
			moved.Status = state.StatusStruck
			if err := state.Save(proj, moved); err != nil {
				t.Errorf("state.Save: %v", err)
			}
		},
	}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if got.Status != state.StatusStruck {
		t.Fatalf("expected the moved task left alone, got %s", got.Status)
	}
}

func TestTick_ReopensBlockedUnconfirmedAndShippedTasksToo(t *testing.T) {
	for _, status := range []state.Status{state.StatusBlocked, state.StatusUnconfirmed, state.StatusShipped} {
		t.Run(string(status), func(t *testing.T) {
			home := t.TempDir()
			proj := projectRoot(home, "proj1")
			task := savedTask(t, proj, status)
			leaseCamp(t, proj, task.ID)

			client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}}
			if _, err := sentinel.Tick(home, client); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			got, _ := state.Load(proj, task.ID)
			if got.Status != state.StatusRunning {
				t.Errorf("expected %s reopened to running, got %s", status, got.Status)
			}
		})
	}
}

// A shipped soldier prompted by hand reopens like a done one, and settles
// back to done (the PR lacks its new work until shipped again) with one wake.
func TestTick_ReopenedShippedTaskSettlesToDoneWithOneWake(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := savedTask(t, proj, state.StatusShipped)
	leaseCamp(t, proj, task.ID)

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 0 {
		t.Fatalf("reopening must not wake, woke=%d err=%v", woke, err)
	}
	got, _ := state.Load(proj, task.ID)
	if got.Status != state.StatusRunning {
		t.Fatalf("expected the shipped task reopened to running, got %s", got.Status)
	}

	client.statuses["vx-do-the-thing"] = "done"
	got.UpdatedAt = time.Now().Add(-time.Minute)
	if err := state.Save(proj, got); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	for i, want := range []int{1, 0} {
		if woke, err := sentinel.Tick(home, client); err != nil || woke != want {
			t.Fatalf("tick %d: expected woke=%d, got %d err=%v", i+1, want, woke, err)
		}
	}
	wakes, err := sentinel.Drain(proj)
	if err != nil || len(wakes) != 1 || wakes[0].OldStatus != state.StatusRunning || wakes[0].NewStatus != state.StatusDone {
		t.Fatalf("expected one running -> done wake, got %+v err=%v", wakes, err)
	}
	if final, _ := state.Load(proj, task.ID); final.Status != state.StatusDone {
		t.Errorf("expected done, got %s", final.Status)
	}
}

func TestTick_DoesNotReopenWhenNotWorking(t *testing.T) {
	for _, live := range []string{"idle", "done", "blocked", "unknown", ""} {
		t.Run(live, func(t *testing.T) {
			home := t.TempDir()
			proj := projectRoot(home, "proj1")
			task := savedTask(t, proj, state.StatusDone)
			leaseCamp(t, proj, task.ID)

			client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": live}}
			if _, err := sentinel.Tick(home, client); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			got, _ := state.Load(proj, task.ID)
			if got.Status != state.StatusDone {
				t.Errorf("live=%q: expected done to stay done, got %s", live, got.Status)
			}
		})
	}
}

// A struck camp has no lease and no pane: it is never probed, so a long
// history of finished tasks costs no herdr calls.
func TestTick_DoesNotProbeStruckTasks(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := savedTask(t, proj, state.StatusDone)
	strikeCamp(t, proj)

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	got, _ := state.Load(proj, task.ID)
	if got.Status != state.StatusDone {
		t.Errorf("expected an unleased done task untouched, got %s", got.Status)
	}
}

func TestTick_ReopenNeverTouchesInterruptedOrFailed(t *testing.T) {
	for _, status := range []state.Status{state.StatusInterrupted, state.StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			home := t.TempDir()
			proj := projectRoot(home, "proj1")
			task := savedTask(t, proj, status)
			leaseCamp(t, proj, task.ID)

			client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}}
			if _, err := sentinel.Tick(home, client); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			got, _ := state.Load(proj, task.ID)
			if got.Status != status {
				t.Errorf("expected %s untouched, got %s", status, got.Status)
			}
		})
	}
}

// A pane that is gone, or a herdr hiccup, while probing a settled task is
// not an interruption and not an error: the task is left exactly as it was.
func TestTick_ReopenProbeFailureLeavesTaskAlone(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := savedTask(t, proj, state.StatusDone)
	leaseCamp(t, proj, task.ID)

	client := &fakeHerdr{err: &herdr.APIError{Code: "agent_not_found", Message: "gone"}}
	for i := 0; i < 3; i++ {
		woke, err := sentinel.Tick(home, client)
		if err != nil || woke != 0 {
			t.Fatalf("Tick: woke=%d err=%v", woke, err)
		}
	}
	got, _ := state.Load(proj, task.ID)
	if got.Status != state.StatusDone || !got.AgentNotFoundSince.IsZero() {
		t.Errorf("expected the done task untouched, got status=%s notFoundSince=%v", got.Status, got.AgentNotFoundSince)
	}
}

func TestTick_CorruptPoolSkipsReopenWithoutFailingTheTick(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := savedTask(t, proj, state.StatusDone)
	if err := os.MkdirAll(filepath.Join(proj, "camps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "camps", "pool.json"), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "working"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick must tolerate an unreadable pool: %v", err)
	}
	got, _ := state.Load(proj, task.ID)
	if got.Status != state.StatusDone {
		t.Errorf("expected done untouched, got %s", got.Status)
	}
}

// settleOneDone runs a Tick that settles a fresh running mission to done
// and returns it, with its wake pending in proj.
func settleOneDone(t *testing.T, home, proj, agentName string) state.Task {
	t.Helper()
	task := newRunningTask(t, proj, agentName)
	client := &fakeHerdr{statuses: map[string]string{agentName: "done"}}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}
	return task
}

func wakeFileExists(proj, taskID string) bool {
	_, err := os.Stat(filepath.Join(proj, "wakes", taskID+".json"))
	return err == nil
}

// A wake for a task whose camp was struck since is not news: the soldier
// and its pane are gone. It is consumed, not returned and not kept.
func TestDrain_DropsAWakeForAStruckTask(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := settleOneDone(t, home, proj, "vx-do-the-thing")

	strikeCamp(t, proj)

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 0 {
		t.Errorf("expected the struck task's wake dropped, got %+v", wakes)
	}
	if wakeFileExists(proj, task.ID) {
		t.Error("expected the stale wake file consumed")
	}
}

// A wake whose task has moved on since (here: the commander re-prompted it
// and it is running again) is stale: whoever acted already knows.
func TestDrain_DropsAWakeWhoseStatusChanged(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := settleOneDone(t, home, proj, "vx-do-the-thing")

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	got.Status = state.StatusRunning
	if err := state.Save(proj, got); err != nil {
		t.Fatal(err)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil || len(wakes) != 0 {
		t.Errorf("expected the superseded wake dropped, got %+v err=%v", wakes, err)
	}
}

// A done mission whose commits were landed since (its branch is now inside
// its base) is old news even though its camp is still leased.
func TestDrain_DropsAWakeForALandedMission(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := settleOneDone(t, home, proj, "vx-do-the-thing")

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	// What land does to the base: it now contains the camp's commits.
	runGitT(t, got.CampPath, "branch", "-f", got.CampBase, "HEAD")

	wakes, err := sentinel.Drain(proj)
	if err != nil || len(wakes) != 0 {
		t.Errorf("expected the landed mission's wake dropped, got %+v err=%v", wakes, err)
	}
}

// A wake for a task that no longer exists is dropped.
func TestDrain_DropsAWakeForAMissingTask(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := settleOneDone(t, home, proj, "vx-do-the-thing")

	if err := os.Remove(filepath.Join(proj, "tasks", task.ID+".json")); err != nil {
		t.Fatal(err)
	}
	wakes, err := sentinel.Drain(proj)
	if err != nil || len(wakes) != 0 {
		t.Errorf("expected the orphan wake dropped, got %+v err=%v", wakes, err)
	}
}

// The reported incident: a backlog of old wakes (tasks since landed and
// struck) built up while nobody was draining, and replayed all at once.
// Only the one task still waiting on the commander is delivered.
func TestDrain_ReplaysNoStaleBacklog(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")

	var stale []state.Task
	for i := 0; i < 14; i++ {
		stale = append(stale, settleOneDone(t, home, proj, fmt.Sprintf("vx-old-%d", i)))
	}
	live := settleOneDone(t, home, proj, "vx-current")

	// Everything but the current soldier was landed and struck.
	pool := filepath.Join(proj, "camps", "pool.json")
	if err := os.WriteFile(pool, []byte(`{"schema_version":0,"slots":[{"number":1,"branch":"vexillum/x","leased_by":"`+live.ID+`"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 || wakes[0].TaskID != live.ID {
		t.Fatalf("expected only the current task's wake, got %d: %+v", len(wakes), wakes)
	}
	for _, task := range stale {
		if wakeFileExists(proj, task.ID) {
			t.Errorf("expected stale wake file for %s consumed", task.ID)
		}
	}
	if again, _ := sentinel.Drain(proj); len(again) != 0 {
		t.Errorf("expected nothing on a second drain, got %+v", again)
	}
}

// Concurrent drains (the Stop hook's await racing a manual drain) never
// both deliver the same wake.
func TestDrain_ConcurrentDrainsDeliverEachWakeOnce(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	for i := 0; i < 5; i++ {
		settleOneDone(t, home, proj, fmt.Sprintf("vx-task-%d", i))
	}

	var (
		mu        sync.Mutex
		delivered = map[string]int{}
		wg        sync.WaitGroup
	)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wakes, err := sentinel.Drain(proj)
			if err != nil {
				t.Errorf("Drain: %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, w := range wakes {
				delivered[w.TaskID]++
			}
		}()
	}
	wg.Wait()

	if len(delivered) != 5 {
		t.Errorf("expected all 5 wakes delivered, got %v", delivered)
	}
	for id, n := range delivered {
		if n != 1 {
			t.Errorf("wake for %s delivered %d times, want exactly once", id, n)
		}
	}
}

// writeFutureSchemaTask drops a task file written by a newer vexillum into
// proj's tasks/, the way an unreadable file shows up in the wild.
func writeFutureSchemaTask(t *testing.T, proj string) string {
	t.Helper()
	dir := filepath.Join(proj, "tasks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "future.json")
	body := `{"schema_version":3,"id":"future","kind":"mission","status":"running","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// An unreadable task file in one project (here a newer schema version, the
// field case: "unsupported schema version 3 (expected 0 to 1)") used to abort the
// whole Tick, so a soldier finishing in a healthy project stayed running
// forever. The healthy project's soldier must still settle, and so must a
// healthy task sitting beside the unreadable file.
func TestTick_UnreadableTaskFileDoesNotBlockHealthyTasks(t *testing.T) {
	home := t.TempDir()
	broken := projectRoot(home, "aaa-broken") // sweeps before the healthy project
	healthy := projectRoot(home, "zzz-healthy")
	writeFutureSchemaTask(t, broken)
	sibling := newRunningTask(t, broken, "vx-sibling")
	task := newRunningTask(t, healthy, "vx-healthy")

	client := &fakeHerdr{statuses: map[string]string{"vx-sibling": "done", "vx-healthy": "done"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick must not fail on an unreadable task file: %v", err)
	}
	if woke != 2 {
		t.Errorf("expected 2 wakes, got %d", woke)
	}
	for _, c := range []struct {
		root string
		id   string
	}{{healthy, task.ID}, {broken, sibling.ID}} {
		got, err := state.Load(c.root, c.id)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got.Status != state.StatusDone {
			t.Errorf("task %s in %s: expected done, got %s", c.id, c.root, got.Status)
		}
	}
}

// A project whose sweep fails outright (here: tasks/ is a file, so it cannot
// be listed) is skipped; the projects after it are still processed.
func TestTick_UnreadableProjectDoesNotBlockOtherProjects(t *testing.T) {
	home := t.TempDir()
	badRoot := projectRoot(home, "aaa-bad")
	if err := os.MkdirAll(badRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badRoot, "tasks"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	healthy := projectRoot(home, "zzz-healthy")
	task := newRunningTask(t, healthy, "vx-healthy")

	var log bytes.Buffer
	client := &fakeHerdr{statuses: map[string]string{"vx-healthy": "done"}}
	woke, err := sentinel.NewSweeper(&log).Tick(home, client)
	if err != nil || woke != 1 {
		t.Fatalf("Tick: woke=%d err=%v", woke, err)
	}
	got, _ := state.Load(healthy, task.ID)
	if got.Status != state.StatusDone {
		t.Errorf("expected the healthy project's task done, got %s", got.Status)
	}
	if !strings.Contains(log.String(), "skipping project "+badRoot) {
		t.Errorf("expected a warning naming the skipped project, got %q", log.String())
	}
}

// The sentinel polls every few seconds: a file that stays unreadable is
// warned about once, not once per tick, and warned about again if it is
// fixed and later breaks again.
func TestSweeper_WarnsOncePerProblem(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	path := writeFutureSchemaTask(t, proj)
	client := &fakeHerdr{}

	var log bytes.Buffer
	sweeper := sentinel.NewSweeper(&log)
	for i := 0; i < 3; i++ {
		if _, err := sweeper.Tick(home, client); err != nil {
			t.Fatalf("Tick %d: %v", i, err)
		}
	}
	warning := "sentinel: warning: skipping unreadable task file: " + path + ": unsupported schema version 3 (expected 0 to 1)\n"
	if log.String() != warning {
		t.Fatalf("expected exactly one warning across 3 ticks:\nwant %q\n got %q", warning, log.String())
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := sweeper.Tick(home, client); err != nil {
		t.Fatalf("Tick after fix: %v", err)
	}
	writeFutureSchemaTask(t, proj)
	if _, err := sweeper.Tick(home, client); err != nil {
		t.Fatalf("Tick after re-break: %v", err)
	}
	if got := strings.Count(log.String(), "unsupported schema version 3"); got != 2 {
		t.Errorf("expected the re-broken file to be warned about again (2 warnings total), got %d:\n%s", got, log.String())
	}
}

// A soldier that went idle without a completion signal, a pause or a question,
// whose dispatch never recorded the prompt as submitted, was never sent its
// prompt (vx dispatch died between pasting and submitting it). Once the
// confirm window has held, the task is interrupted, not unconfirmed, so 'vx
// redispatch' can recover it.
func TestTick_IdleWithNoRecordedPromptBecomesInterruptedNotUnconfirmed(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.PromptSubmittedAt = time.Time{}
	task.IdleUnconfirmedSince = time.Now().Add(-31 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	woke, err := sentinel.Tick(home, client)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if woke != 1 {
		t.Fatalf("expected 1 wake, got %d", woke)
	}

	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != state.StatusInterrupted {
		t.Errorf("expected status interrupted, got %s", got.Status)
	}
	if !strings.Contains(got.Output, "redispatch") || !strings.Contains(got.Output, "without ever being sent its prompt") {
		t.Errorf("expected a note pointing at redispatch, got %q", got.Output)
	}
	if !got.IdleUnconfirmedSince.IsZero() {
		t.Error("expected the idle mark cleared once interrupted")
	}

	wakes, err := sentinel.Drain(proj)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if len(wakes) != 1 || wakes[0].NewStatus != state.StatusInterrupted {
		t.Errorf("expected one wake -> interrupted, got %+v", wakes)
	}
}

// The same idle soldier is still held for the confirm window first: dispatch
// may simply not have recorded the prompt yet, and a task is never condemned
// on one observation.
func TestTick_IdleWithNoRecordedPromptWaitsOutTheConfirmWindow(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.PromptSubmittedAt = time.Time{}
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	if woke, err := sentinel.Tick(home, client); err != nil || woke != 0 {
		t.Fatalf("Tick = %d, %v; want 0, nil", woke, err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != state.StatusRunning || got.IdleUnconfirmedSince.IsZero() {
		t.Errorf("expected running with the idle mark set, got %s %v", got.Status, got.IdleUnconfirmedSince)
	}
}

// A real completion signal beats the missing record: a mission with a commit
// has plainly been prompted, whatever the task file says (a task dispatched
// by a build that did not record the prompt, for one).
func TestTick_CompletionSignalSettlesDoneEvenWithNoRecordedPrompt(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	task := newRunningTask(t, proj, "vx-do-the-thing")
	task.PromptSubmittedAt = time.Time{}
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != state.StatusDone {
		t.Errorf("expected done, got %s", got.Status)
	}
}

// With the prompt recorded, an unexplained idle turn is unconfirmed as ever,
// and its note says how to carry it on, since redispatch does not take it.
func TestTick_IdleWithRecordedPromptNoteExplainsHowToCarryOn(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.IdleUnconfirmedSince = time.Now().Add(-31 * time.Second)
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Status != state.StatusUnconfirmed {
		t.Fatalf("expected unconfirmed, got %s", got.Status)
	}
	for _, want := range []string{"Only an interrupted or failed task can be re-dispatched", " prompt", "strike --discard"} {
		if !strings.Contains(got.Output, want) {
			t.Errorf("expected the note to contain %q, got %q", want, got.Output)
		}
	}
}

// The sentinel writes back a snapshot it read before dispatch recorded the
// prompt as submitted; that write must not erase the record.
func TestTick_KeepsAPromptRecordedWhileTheSnapshotWasInFlight(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	campPath, base := newEmptyMissionCamp(t)
	task := newRunningMissionTaskWithCamp(t, proj, "vx-do-the-thing", campPath, base)
	task.PromptSubmittedAt = time.Time{}
	if err := state.Save(proj, task); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	// Dispatch records the prompt while the sentinel's herdr call is in flight.
	recorded := time.Now().UTC().Truncate(time.Second)
	client := &fakeHerdr{statuses: map[string]string{"vx-do-the-thing": "idle"}}
	client.onStatus = func() {
		if _, err := state.Update(proj, task.ID, func(current *state.Task) (bool, error) {
			current.PromptSubmittedAt = recorded
			return true, nil
		}); err != nil {
			t.Errorf("state.Update: %v", err)
		}
	}
	if _, err := sentinel.Tick(home, client); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	got, err := state.Load(proj, task.ID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !got.PromptSubmittedAt.Equal(recorded) {
		t.Errorf("PromptSubmittedAt = %v, want %v", got.PromptSubmittedAt, recorded)
	}
	if got.IdleUnconfirmedSince.IsZero() {
		t.Error("expected the idle mark to be saved")
	}
}

// A soldier on another terminal backend is not this client's to look for: the
// herdr TUI sentinel must not ask about an hc soldier (it would find it gone and
// mark it interrupted), and an hc one must not touch a herdr TUI soldier.
type hcNamed struct{ *fakeHerdr }

func (hcNamed) BackendName() string { return "hc" }

func TestTick_LeavesSoldiersOfAnotherBackendAlone(t *testing.T) {
	home := t.TempDir()
	proj := projectRoot(home, "proj1")
	hcTask := newRunningTask(t, proj, "vx-on-hc")
	tuiTask := newRunningTask(t, proj, "vx-on-tui")
	if _, err := state.Update(proj, hcTask.ID, func(current *state.Task) (bool, error) {
		current.Backend = "hc"
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}

	statuses := map[string]string{"vx-on-hc": "done", "vx-on-tui": "done"}
	notFound := &herdr.APIError{Code: "agent_not_found", Message: "gone"}

	// The herdr TUI sentinel (a client that names no backend) settles its own
	// soldier and never asks about the hc one.
	tui := &fakeHerdr{statuses: statuses, errFor: map[string]error{"vx-on-hc": notFound}}
	if _, err := sentinel.Tick(home, tui); err != nil {
		t.Fatal(err)
	}
	got, _ := state.Load(proj, hcTask.ID)
	if got.Status != state.StatusRunning || !got.AgentNotFoundSince.IsZero() {
		t.Errorf("the hc soldier was touched by the herdr sentinel: status %s, not-found since %v", got.Status, got.AgentNotFoundSince)
	}
	got, _ = state.Load(proj, tuiTask.ID)
	if got.Status != state.StatusDone {
		t.Errorf("the herdr soldier = %s, want done", got.Status)
	}

	// An hc sentinel settles the hc soldier.
	if _, err := sentinel.Tick(home, hcNamed{&fakeHerdr{statuses: statuses}}); err != nil {
		t.Fatal(err)
	}
	got, _ = state.Load(proj, hcTask.ID)
	if got.Status != state.StatusDone {
		t.Errorf("the hc soldier = %s, want done under the hc sentinel", got.Status)
	}
}

func TestPublishInfoFor_RecordsTheBackend(t *testing.T) {
	home := t.TempDir()
	build, err := sentinel.CurrentBuild("test")
	if err != nil {
		t.Fatal(err)
	}
	release, err := sentinel.AcquireLockRetiring(home, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := sentinel.PublishInfoFor(home, build, "hc"); err != nil {
		t.Fatal(err)
	}
	info, ok := sentinel.LiveInfo(home)
	if !ok || info.Backend != "hc" {
		t.Errorf("LiveInfo = %+v, %v; want backend hc", info, ok)
	}
	if err := sentinel.PublishInfoFor(home, build, "herdr"); err != nil {
		t.Fatal(err)
	}
	if info, _ := sentinel.LiveInfo(home); info.Backend != "" {
		t.Errorf("the herdr TUI is recorded as no backend (as before backends existed), got %q", info.Backend)
	}
}
