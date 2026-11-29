package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/isaias-alt/vexillum/internal/camp"
	"github.com/isaias-alt/vexillum/internal/cmdname"
	"github.com/isaias-alt/vexillum/internal/herdr"
	"github.com/isaias-alt/vexillum/internal/models"
	"github.com/isaias-alt/vexillum/internal/pause"
	"github.com/isaias-alt/vexillum/internal/project"
	"github.com/isaias-alt/vexillum/internal/report"
	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

const redispatchUsage = `Re-dispatch an interrupted or failed task from its original prompt.

Usage:
  ` + cmdname.Name + ` redispatch <task-id> [--profile <name>]

Only a task in status "interrupted" or "failed" can be re-dispatched. This is
re-dispatch, not resumption: the task's dirty camp (working tree and any
commits it never landed) is discarded, a fresh camp is created, and the
mission is relaunched from its original prompt as if freshly dispatched -
none of the dead soldier's partial work or agent session is recovered.

Without --profile, the task is relaunched on the harness it was dispatched with,
and for opencode on the generation (1.x or 2.x) recorded at dispatch: if a
different one is installed now, it is refused with a message saying so, before
anything is discarded. Pass --profile <name> to switch the task to another
profile and harness (for example after quota exhaustion or auth failure); its
old harness session and failure record are cleared. Requires
HERDR_WORKSPACE_ID (run this from inside a herdr-managed pane) or, with the
hc backend, HC_TERMINAL_ID (run it from inside a Herdr app terminal), and
both herdr (not needed with the hc backend) and that harness's CLI (claude, pi,
opencode or agy) on PATH; if any is missing it says so
and exits before creating anything.
`

// Redispatch runs the "vx redispatch" command.
func Redispatch(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Print(redispatchUsage)
		return 0
	}
	if len(args) == 0 {
		fmt.Print(redispatchUsage)
		return 1
	}

	taskID, profile, err := parseRedispatchArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
		return 1
	}

	projectDir, vexillumHome, err := resolveDirs()
	if err != nil {
		fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
		return 1
	}

	targetHarness := taskHarness(projectDir, vexillumHome, taskID)
	if profile != "" {
		tbl, err := models.Load(projectDir, vexillumHome)
		if err != nil {
			fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
			return 1
		}
		choice, err := tbl.Lookup(profile)
		if err != nil {
			fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
			return 1
		}
		targetHarness = choice.Harness
	}

	workspaceID, err := harnessPreconditions("redispatch", targetHarness, os.Getenv, exec.LookPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
		return 1
	}

	workspaceID, err = backendWorkspace(workspaceID, vexillumHome, projectDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
		return 1
	}

	ensureSentinelRunning(vexillumHome, os.Stderr)

	return runRedispatchWithProfile(projectDir, vexillumHome, workspaceID, taskID, profile, herdr.Default(), os.Stdout, os.Stderr)
}

func parseRedispatchArgs(args []string) (taskID, profile string, err error) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--profile":
			if i+1 >= len(args) {
				return "", "", fmt.Errorf("--profile requires a value (see '%s models')", cmdname.Name)
			}
			i++
			profile = args[i]
		default:
			if strings.HasPrefix(args[i], "-") {
				return "", "", fmt.Errorf("unknown flag %q", args[i])
			}
			if taskID != "" {
				return "", "", fmt.Errorf("unexpected extra argument %q", args[i])
			}
			taskID = args[i]
		}
	}
	if taskID == "" {
		return "", "", fmt.Errorf("missing task id")
	}
	return taskID, profile, nil
}

// taskHarness is the harness name recorded on the task with the given id, or
// "" (claude) when it cannot be read: the caller only needs it to know which
// CLI must be on PATH, and runRedispatch reports a missing or unreadable task
// with its own, more specific message.
func taskHarness(projectDir, vexillumHome, id string) string {
	if state.ValidateID(id) != nil {
		return ""
	}
	projectRoot, err := project.Root(vexillumHome, projectDir)
	if err != nil {
		return ""
	}
	task, err := state.Load(projectRoot, id)
	if err != nil {
		return ""
	}
	return task.Harness
}

func runRedispatch(projectDir, vexillumHome, workspaceID, taskID string, client herdr.Client, stdout, stderr io.Writer) int {
	return runRedispatchWithProfile(projectDir, vexillumHome, workspaceID, taskID, "", client, stdout, stderr)
}

type redispatchOverride struct {
	set       bool
	profile   string
	harness   string
	model     string
	effort    string
	fallbacks []state.FallbackCandidate
}

func runRedispatchWithProfile(projectDir, vexillumHome, workspaceID, taskID, profile string, client herdr.Client, stdout, stderr io.Writer) int {
	if err := state.ValidateID(taskID); err != nil {
		fmt.Fprintln(stderr, cmdname.Name+":", err)
		return 1
	}

	projectRoot, err := project.Root(vexillumHome, projectDir)
	if err != nil {
		fmt.Fprintln(stderr, cmdname.Name+":", err)
		return 1
	}

	task, err := state.Load(projectRoot, taskID)
	if err != nil {
		fmt.Fprintf(stderr, cmdname.Name+": loading task %s: %v\n", taskID, err)
		return 1
	}

	var override redispatchOverride
	targetHarness := task.Harness
	if profile != "" {
		tbl, err := models.Load(projectDir, vexillumHome)
		if err != nil {
			fmt.Fprintln(stderr, cmdname.Name+":", err)
			return 1
		}
		chain, err := tbl.ResolveChain(profile)
		if err != nil {
			fmt.Fprintln(stderr, cmdname.Name+":", err)
			return 1
		}
		primary := chain[0]
		h := normalizedHarnessName(primary.Harness)
		if err := soldier.ValidateModelEffort(h, primary.Model, primary.Effort); err != nil {
			fmt.Fprintln(stderr, cmdname.Name+":", err)
			return 1
		}
		override = redispatchOverride{
			set:       true,
			profile:   primary.Profile,
			harness:   h,
			model:     primary.Model,
			effort:    primary.Effort,
			fallbacks: toFallbackCandidates(chain[1:]),
		}
		targetHarness = h
	}

	// The target harness must be one this build can drive; checked before the
	// old camp is discarded so the task is left as it was on error.
	if _, err := soldier.HarnessFor(targetHarness); err != nil {
		fmt.Fprintf(stderr, cmdname.Name+": task %s: %v\n", taskID, err)
		return 1
	}

	// The generation of the harness CLI the task was dispatched on is the one
	// it is relaunched on (unless --profile explicitly switches profiles).
	major, version, err := soldier.DetectHarnessVersion(targetHarness)
	if err != nil {
		fmt.Fprintf(stderr, cmdname.Name+": task %s: %v\n", taskID, err)
		return 1
	}
	if !override.set && task.HarnessMajor != 0 && major != task.HarnessMajor {
		fmt.Fprintf(stderr, cmdname.Name+": task %s was dispatched on %s %d.x but %s %s is installed now: install the %d.x it was dispatched on to redispatch it, or strike it and dispatch a new task\n",
			taskID, task.Harness, task.HarnessMajor, task.Harness, version, task.HarnessMajor)
		return 1
	}

	if task.Status != state.StatusInterrupted && task.Status != state.StatusFailed {
		hint := "a done mission is landed with '" + cmdname.Name + " land' and struck; a running one is left alone"
		if task.Status == state.StatusUnconfirmed {
			hint = "an unconfirmed soldier's pane is still open, so check it, then carry it on with '" + cmdname.Name + " prompt', or abandon it with '" + cmdname.Name + " strike --discard' once the general approves"
		}
		fmt.Fprintf(stderr, cmdname.Name+": task %s is %s, not interrupted or failed - only an interrupted or failed task can be re-dispatched (%s)\n", taskID, task.Status, hint)
		return 1
	}

	if task.CampSlot != 0 {
		c, err := camp.Resolve(projectDir, vexillumHome, task.CampSlot)
		if err != nil {
			fmt.Fprintf(stderr, cmdname.Name+": resolving old camp: %v\n", err)
			return 1
		}
		if err := soldier.DiscardInHerdr(task, c, client); err != nil {
			fmt.Fprintf(stderr, cmdname.Name+": discarding old camp: %v\n", err)
			return 1
		}
	}

	if task.HerdrAgentName != "" {
		if err := report.Remove(projectRoot, task.HerdrAgentName, task.ID); err != nil {
			fmt.Fprintf(stderr, cmdname.Name+": %v\n", err)
			return 1
		}
		if err := pause.Remove(projectRoot, task.HerdrAgentName); err != nil {
			fmt.Fprintf(stderr, cmdname.Name+": %v\n", err)
			return 1
		}
	}

	task, err = updateRedispatchReset(projectRoot, taskID, major, version, override)
	if err != nil {
		fmt.Fprintf(stderr, cmdname.Name+": persisting reset task: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "redispatching task %s (redispatch #%d)\n", task.ID, task.Redispatches)
	return acquireAndRunInHerdr(projectDir, vexillumHome, workspaceID, task, client, stdout, stderr)
}

// updateRedispatchReset puts a task back to the state of a fresh dispatch that
// has not acquired a camp yet, and returns it as saved. It sets only the
// fields a re-dispatch owns: the counter, the status, the old camp and herdr
// assignment, the dead soldier's transcript, exit code and question (and new
// profile/harness fields when override.set is true).
func updateRedispatchReset(projectRoot, taskID string, major int, version string, override redispatchOverride) (state.Task, error) {
	var reset state.Task
	_, err := state.Update(projectRoot, taskID, func(task *state.Task) (bool, error) {
		task.Redispatches++
		if override.set {
			task.Profile = override.profile
			task.Harness = override.harness
			task.Model = override.model
			task.Effort = override.effort
			task.FallbackChain = override.fallbacks
			task.HarnessMajor = major
			task.HarnessVersion = version
			task.HarnessSession = ""
		} else if task.HarnessMajor == 0 {
			// A task that recorded no generation (edited by hand) takes the
			// one installed now; a recorded one is never changed here.
			task.HarnessMajor = major
			task.HarnessVersion = version
		}
		task.Status = state.StatusPending
		task.CampSlot = 0
		task.CampPath = ""
		task.CampBranch = ""
		task.CampBase = ""
		task.HerdrWorkspaceID = ""
		task.HerdrTabID = ""
		task.HerdrPaneID = ""
		task.HerdrAgentName = ""
		task.Output = ""
		task.ExitCode = nil
		task.Decision = nil
		task.Failure = nil
		// Clearing this is not cosmetic: a stale mark left over from the
		// previous life of this task would let sentinel.Tick's
		// notFoundConfirmWindow (already elapsed, since it's what got this
		// task marked interrupted in the first place) condemn the freshly
		// re-dispatched task back to interrupted on its very first
		// AgentStatus hiccup.
		task.AgentNotFoundSince = time.Time{}
		task.PauseSeenAt = time.Time{}
		// The new launch records its own prompt delivery; a stale stamp from
		// the previous one would hide that it never happened.
		task.PromptSubmittedAt = time.Time{}
		task.UpdatedAt = time.Now().UTC()
		reset = *task
		return true, nil
	})
	return reset, err
}
