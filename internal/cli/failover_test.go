package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/isaias-alt/vexillum/internal/health"
	"github.com/isaias-alt/vexillum/internal/models"
	vxproject "github.com/isaias-alt/vexillum/internal/project"
	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

func TestSelectDispatchCandidate_SkipsCoolingDownProfile(t *testing.T) {
	projectDir := initDispatchTestProject(t)
	home := t.TempDir()
	projectRoot, err := vxproject.Root(home, projectDir)
	if err != nil {
		t.Fatal(err)
	}

	modelsJSON := `{
		"profiles": {
			"scout-facts": {"fallback": ["scout-facts-agy"]},
			"scout-facts-agy": {
				"harness": "agy",
				"model": "gemini-4-neon-low",
				"effort": "low",
				"when": "Agy fallback"
			}
		}
	}`
	if err := os.MkdirAll(filepath.Join(projectDir, ".vexillum"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, ".vexillum", "models.json"), []byte(modelsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := health.RecordFailure(projectRoot, &state.TaskFailure{
		Class:   state.FailureQuotaExhausted,
		Harness: soldier.HarnessClaude,
		Model:   "haiku",
		Summary: "5-hour limit",
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	tbl, err := models.Load(projectDir, home)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := tbl.ResolveChain("scout-facts")
	if err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	env := func(k string) string {
		if k == "HERDR_WORKSPACE_ID" {
			return "w1"
		}
		return ""
	}
	lookPath := func(bin string) (string, error) { return "/usr/local/bin/" + bin, nil }

	chosen, remaining, workspaceID, err := selectDispatchCandidate(projectRoot, chain, env, lookPath, &stderr)
	if err != nil {
		t.Fatalf("selectDispatchCandidate: %v", err)
	}
	if workspaceID != "w1" {
		t.Errorf("workspaceID = %q, want w1", workspaceID)
	}
	if chosen.Profile != "scout-facts-agy" || chosen.Harness != soldier.HarnessAgy || chosen.Model != "gemini-4-neon-low" {
		t.Errorf("chosen = %+v, want scout-facts-agy", chosen)
	}
	if len(remaining) != 0 {
		t.Errorf("remaining = %+v, want empty", remaining)
	}
	if !strings.Contains(stderr.String(), "scout-facts-agy") {
		t.Errorf("stderr = %q, expected failover notice", stderr.String())
	}
}

func TestParseRedispatchArgs(t *testing.T) {
	id, prof, err := parseRedispatchArgs([]string{"abc123", "--profile", "scout-facts-agy"})
	if err != nil || id != "abc123" || prof != "scout-facts-agy" {
		t.Fatalf("got (%q, %q, %v)", id, prof, err)
	}
	id, prof, err = parseRedispatchArgs([]string{"--profile", "scout-facts-agy", "abc123"})
	if err != nil || id != "abc123" || prof != "scout-facts-agy" {
		t.Fatalf("got (%q, %q, %v)", id, prof, err)
	}
	id, prof, err = parseRedispatchArgs([]string{"abc123"})
	if err != nil || id != "abc123" || prof != "" {
		t.Fatalf("got (%q, %q, %v)", id, prof, err)
	}
}

func TestRunRedispatch_FailedTaskSwitchesHarnessWithProfile(t *testing.T) {
	projectDir := initDispatchTestProject(t)
	if err := writeLocalConfig(filepath.Join(projectDir, ".vexillum")); err != nil {
		t.Fatal(err)
	}
	modelsJSON := `{
		"profiles": {
			"scout-facts-agy": {
				"harness": "agy",
				"model": "gemini-4-neon-low",
				"effort": "low",
				"when": "Agy scout"
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(projectDir, ".vexillum", "models.json"), []byte(modelsJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	projectRoot, err := vxproject.Root(home, projectDir)
	if err != nil {
		t.Fatal(err)
	}

	task, err := state.New(state.KindScout, "check docs")
	if err != nil {
		t.Fatal(err)
	}
	task.Status = state.StatusFailed
	task.Harness = soldier.HarnessOpenCode
	task.HarnessMajor = 2
	task.HarnessVersion = "2.2.7"
	task.HarnessSession = "ses_dead"
	task.Model = "opencode/deepseek-v4.1-flash-free"
	task.Failure = &state.TaskFailure{Class: state.FailureQuotaExhausted, Summary: "daily cap"}
	if err := state.Save(projectRoot, task); err != nil {
		t.Fatal(err)
	}

	client := &fakeHerdr{tabID: "w1:t2", paneID: "w1:p2", promptStatus: "done"}
	var stdout, stderr bytes.Buffer
	code := runRedispatchWithProfile(projectDir, home, "w1", task.ID, "scout-facts-agy", client, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}

	got, err := state.Load(projectRoot, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Harness != soldier.HarnessAgy || got.Profile != "scout-facts-agy" || got.Model != "gemini-4-neon-low" {
		t.Errorf("task = (%q, %q, %q), want (agy, scout-facts-agy, gemini-4-neon-low)", got.Harness, got.Profile, got.Model)
	}
	if got.HarnessSession != "" {
		t.Errorf("HarnessSession = %q, want cleared when switching harness", got.HarnessSession)
	}
	if got.Failure != nil {
		t.Errorf("Failure = %+v, want nil after redispatch", got.Failure)
	}
}

func TestRunDispatchWithFallback_LaunchQuotaFailsOverToAgy(t *testing.T) {
	projectDir := initDispatchTestProject(t)
	if err := writeLocalConfig(filepath.Join(projectDir, ".vexillum")); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	projectRoot, err := vxproject.Root(home, projectDir)
	if err != nil {
		t.Fatal(err)
	}

	oldLook, oldDetect := cliFailoverLookPath, cliFailoverDetectVersion
	cliFailoverLookPath = func(bin string) (string, error) { return "/usr/local/bin/" + bin, nil }
	cliFailoverDetectVersion = func(h string) (int, string, error) { return 0, "", nil }
	t.Cleanup(func() {
		cliFailoverLookPath, cliFailoverDetectVersion = oldLook, oldDetect
	})

	// First prompt fast-settles blocked with a quota screen on claude; second
	// launch on agy runs cleanly.
	client := &launchFailoverHerdr{
		firstVisible: "You've hit your 5-hour limit · resets at 8:00 PM",
	}
	var stdout, stderr bytes.Buffer
	fallbacks := []state.FallbackCandidate{
		{Profile: "scout-facts-agy", Harness: soldier.HarnessAgy, Model: "gemini-4-neon-low", Effort: "low"},
	}
	code := runDispatchWithFallback(
		projectDir, home, "w1", "check status", state.KindScout,
		"scout-facts", "haiku", "low", soldier.HarnessClaude, fallbacks,
		client, &stdout, &stderr,
	)
	if code != 0 {
		t.Fatalf("code = %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if len(client.kinds) != 2 || client.kinds[0] != "claude" || client.kinds[1] != "agy" {
		t.Fatalf("started kinds = %v, want [claude agy]", client.kinds)
	}
	if _, active, err := health.ActiveCooldown(projectRoot, soldier.HarnessClaude, "haiku", time.Now().UTC()); err != nil || !active {
		t.Errorf("expected claude/haiku cooldown recorded, active=%v err=%v", active, err)
	}
}

type launchFailoverHerdr struct {
	fakeHerdr
	firstVisible string
	kinds        []string
}

func (f *launchFailoverHerdr) CreateTab(workspaceID, cwd, label string, env ...string) (string, string, error) {
	return "w1:t1", "w1:p1", nil
}

func (f *launchFailoverHerdr) AgentStart(name, kind, paneID string, agentArgs ...string) error {
	f.kinds = append(f.kinds, kind)
	return nil
}

func (f *launchFailoverHerdr) AgentPrompt(name, text string, until []string, timeoutMS int) (string, error) {
	if len(f.kinds) == 1 {
		return "blocked", nil
	}
	return "done", nil
}

func (f *launchFailoverHerdr) AgentReadVisible(name string) (string, error) {
	if len(f.kinds) == 1 {
		return f.firstVisible, nil
	}
	return "", nil
}
