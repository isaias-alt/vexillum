package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/isaias-alt/vexillum/internal/cmdname"
	"github.com/isaias-alt/vexillum/internal/health"
	"github.com/isaias-alt/vexillum/internal/herdr"
	"github.com/isaias-alt/vexillum/internal/models"
	"github.com/isaias-alt/vexillum/internal/project"
	"github.com/isaias-alt/vexillum/internal/scaffold"
	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

const dispatchUsage = `Dispatch a soldier (mission or scout) into an isolated camp.

Usage:
  ` + cmdname.Name + ` dispatch <prompt> [--kind mission|scout] [--profile <name>] [--model <model>] [--effort <level>]

A mission changes code and delivers something to land; a scout only
investigates and reports back (default: mission).

--model and --effort are passed straight through to the harness's real CLI.
On claude (the default): --model haiku, sonnet, opus, fable or a full model id such as
claude-sonnet-5-5; --effort low,
medium, high, xhigh or max. On a profile that selects the pi harness: --model
is a provider/id such as anthropic/claude-sonnet-5 (it becomes pi --model) and
--effort is a thinking level, off, minimal, low, medium, high, xhigh or max (it
becomes pi --thinking, which pi clamps to what the model supports). vexillum
only validates the value has the right shape for the harness - it never picks
one for you.

--profile <name> looks the model and effort up in the profile table
('` + cmdname.Name + ` models' lists it: <project>/.vexillum/models.json over the
optional ~/.vexillum/models.json over the built-in defaults). An explicit
--model or --effort still wins over the profile. An unknown profile is
an error listing the valid ones; "default" selects the table's default
entry. Which profile fits a task is your call. See the vexillum skill.

A profile may also name the harness (the agent CLI) its soldier runs on, in
models.json: "claude" (the default when it names none), "pi", "opencode" or
"agy" (Google Antigravity CLI). The harness is recorded on the task and kept by
'` + cmdname.Name + ` redispatch'. A pi or agy soldier is answered as free text
when it blocks (neither uses Claude Code's question selector), and needs its
CLI on PATH.

On a profile that selects the agy harness, --model is an Antigravity model slug
such as gemini-4-neon-high or claude-sonnet-5-5-medium ('agy models' lists what
your account can run), and --effort is low, medium, high, xhigh or max. Interactive
soldiers run with --dangerously-skip-permissions inside a herdr pane (or Herdr
app terminal), and first-run camp trust prompts are dismissed automatically.

On a profile that selects the opencode harness, --model is provider/model with
an optional #variant, such as opencode/glm-5.3-flash-free or
anthropic/claude-sonnet-5#high ('opencode models' lists them), and --effort is
only a label that is recorded on the task: it is never turned into an OpenCode
variant, because variant names differ per model. Both OpenCode 1.x (from
1.18.29) and 2.x are driven; the version found on PATH is detected at dispatch
and recorded, and re-dispatch, prompt and decide keep using it. On 2.x the
soldier gets its own OpenCode session on that model and variant, created
through the OpenCode background service (which dispatch starts, from an
environment without OPENCODE_CONFIG, OPENCODE_CONFIG_DIR and
OPENCODE_CONFIG_CONTENT, when none runs) and opened with opencode --session.
Dispatch first checks the provider, model and variant against what OpenCode
lists for the camp, and fails naming what exists when one is not there.
Nothing is written into the camp or the project: its own opencode.json or
opencode.jsonc, agents, default agent and permission denies apply untouched.
The session id is recorded on the task and re-dispatch reuses it. An opencode
soldier is answered as free text when it asks a question, and needs the
opencode CLI on PATH. See '` + cmdname.Name + ` doctor'.

Runs a real, interactive session of the harness (Claude Code by default, with
--dangerously-skip-permissions; pi has no permission prompts to skip and is
started with --approve so it never stops to ask whether to trust the camp) in
a herdr pane (a Herdr app terminal with the hc backend), inside a fresh git worktree isolated from this project's own
working tree: the soldier has full host access under
the invoking OS user (no container, chroot, or other sandbox) - the
worktree only bounds where its commits land, not what it can read,
write, or exfiltrate elsewhere on the machine. Nothing reaches the
project's real history until '` + cmdname.Name + ` land' is explicitly approved;
never dispatch against a prompt, repository, or machine where reading
sensitive host state would be a problem. Requires HERDR_WORKSPACE_ID (run
this from inside a herdr-managed pane) or, with the hc backend, HC_TERMINAL_ID
(run it from inside a Herdr app terminal), and both herdr (not needed with
the hc backend) and the harness's CLI (claude, pi, opencode or agy) on PATH; if any is missing it says so and exits before
creating anything ('` + cmdname.Name + ` doctor' checks your setup).

The task records the commander that dispatched it: the project its Stop hook
await drains and its herdr pane (HERDR_PANE_ID), found from the live await of
that pane, else from where the pane's agent works. The sentinel puts the
soldier's wakes in that commander's own project, so a commander working in one
repository can dispatch into another and still hear the soldier finish. When
the two projects differ, dispatch warns, since status, land, strike and prompt
still run from the project the soldier was dispatched into. Outside a herdr
pane nothing is recorded and the wake stays in the task's own project.

Returns quickly: it submits the prompt and stops waiting as soon as the
soldier is seen working (or has already settled), not for its whole task. A
trivial prompt that settles at once reports its result immediately; anything
else is left running and auto-starts a sentinel (if one isn't already watching this project) to
record its final status. See '` + cmdname.Name + ` sentinel'.
`

// Dispatch runs the "vx dispatch" command.
func Dispatch(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Print(dispatchUsage)
		return 0
	}

	prompt, kind, model, effort, profile, err := parseDispatchArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
		return 1
	}

	projectDir, vexillumHome, err := resolveDirs()
	if err != nil {
		fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
		return 1
	}

	var (
		chosen      models.ProfileChoice
		remaining   []state.FallbackCandidate
		workspaceID string
	)
	if profile != "" {
		chain, err := resolveProfileChain(projectDir, vexillumHome, profile, model, effort)
		if err != nil {
			fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
			return 1
		}
		for _, c := range chain {
			if err := soldier.ValidateModelEffort(c.Harness, c.Model, c.Effort); err != nil {
				fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
				return 1
			}
		}
		projectRoot, err := project.Root(vexillumHome, projectDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
			return 1
		}
		chosen, remaining, workspaceID, err = selectDispatchCandidate(projectRoot, chain, os.Getenv, exec.LookPath, os.Stderr)
		if err != nil {
			fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
			return 1
		}
		model, effort = chosen.Model, chosen.Effort
	} else {
		if err := soldier.ValidateModelEffort("", model, effort); err != nil {
			fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
			return 1
		}
		workspaceID, err = harnessPreconditions("dispatch", "", os.Getenv, exec.LookPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
			return 1
		}
	}

	workspaceID, err = backendWorkspace(workspaceID, vexillumHome, projectDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, cmdname.Name+":", err)
		return 1
	}

	ensureSentinelRunning(vexillumHome, os.Stderr)

	return runDispatchWithFallback(projectDir, vexillumHome, workspaceID, prompt, kind, chosen.Profile, model, effort, chosen.Harness, remaining, herdr.Default(), os.Stdout, os.Stderr)
}

// resolveProfileChain resolves profile and its explicit models.json fallback
// chain, applying explicit --model/--effort overrides only to the primary
// candidate so a Claude alias never leaks into a non-Claude fallback.
func resolveProfileChain(projectDir, vexillumHome, profile, model, effort string) ([]models.ProfileChoice, error) {
	table, err := models.Load(projectDir, vexillumHome)
	if err != nil {
		return nil, err
	}
	chain, err := table.ResolveChain(profile)
	if err != nil {
		return nil, err
	}
	if model != "" {
		chain[0].Model = model
	}
	if effort != "" {
		chain[0].Effort = effort
	}
	return chain, nil
}

// selectDispatchCandidate deterministically picks the first candidate in chain
// whose harness preconditions pass and that is not currently in active
// cooldown. If every precondition-passing candidate is cooling down, it falls
// back to the first precondition-passing candidate with a warning so the user
// is never locked out after fixing auth or renewing a subscription.
func selectDispatchCandidate(
	projectRoot string,
	chain []models.ProfileChoice,
	getenv func(string) string,
	lookPath func(string) (string, error),
	stderr io.Writer,
) (models.ProfileChoice, []state.FallbackCandidate, string, error) {
	now := time.Now().UTC()
	var (
		firstPrecondErr error
		firstValidIdx   = -1
		firstValidWS    string
	)
	for i, cand := range chain {
		ws, err := harnessPreconditions("dispatch", cand.Harness, getenv, lookPath)
		if err != nil {
			if firstPrecondErr == nil {
				firstPrecondErr = err
			}
			continue
		}
		if firstValidIdx < 0 {
			firstValidIdx = i
			firstValidWS = ws
		}
		if entry, cooling, err := health.ActiveCooldown(projectRoot, cand.Harness, cand.Model, now); err == nil && cooling {
			continue
		} else {
			_ = entry
		}
		if i > 0 {
			fmt.Fprintf(stderr, "%s: failover: skipping unavailable primary profile %q, using %q (%s/%s)\n",
				cmdname.Name, chain[0].Profile, cand.Profile, normalizedHarnessName(cand.Harness), cand.Model)
		}
		return cand, toFallbackCandidates(chain[i+1:]), ws, nil
	}
	if firstValidIdx >= 0 {
		cand := chain[firstValidIdx]
		fmt.Fprintf(stderr, "%s: warning: every candidate in fallback chain for %q is in cooldown; trying %q (%s/%s)\n",
			cmdname.Name, chain[0].Profile, cand.Profile, normalizedHarnessName(cand.Harness), cand.Model)
		return cand, toFallbackCandidates(chain[firstValidIdx+1:]), firstValidWS, nil
	}
	return models.ProfileChoice{}, nil, "", firstPrecondErr
}

func normalizedHarnessName(h string) string {
	if h == "" {
		return soldier.HarnessClaude
	}
	return h
}

func toFallbackCandidates(chain []models.ProfileChoice) []state.FallbackCandidate {
	if len(chain) == 0 {
		return nil
	}
	out := make([]state.FallbackCandidate, 0, len(chain))
	for _, c := range chain {
		out = append(out, state.FallbackCandidate{
			Profile: c.Profile,
			Harness: normalizedHarnessName(c.Harness),
			Model:   c.Model,
			Effort:  c.Effort,
		})
	}
	return out
}

// resolveProfile fills model and effort from the named profile, leaving any
// value the caller passed explicitly untouched, and returns the profile's
// harness name ("" when it sets none, which means claude). An empty profile
// is a no-op that returns the caller's values and no harness.
func resolveProfile(projectDir, vexillumHome, profile, model, effort string) (string, string, string, error) {
	if profile == "" {
		return model, effort, "", nil
	}
	table, err := models.Load(projectDir, vexillumHome)
	if err != nil {
		return "", "", "", err
	}
	choice, err := table.Lookup(profile)
	if err != nil {
		return "", "", "", err
	}
	if model == "" {
		model = choice.Model
	}
	if effort == "" {
		effort = choice.Effort
	}
	return model, effort, choice.Harness, nil
}

func parseDispatchArgs(args []string) (prompt string, kind state.Kind, model, effort, profile string, err error) {
	kind = state.KindMission
	var promptParts []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--kind":
			if i+1 >= len(args) {
				return "", "", "", "", "", fmt.Errorf("--kind requires a value (mission or scout)")
			}
			i++
			switch args[i] {
			case "mission":
				kind = state.KindMission
			case "scout":
				kind = state.KindScout
			default:
				return "", "", "", "", "", fmt.Errorf("unknown kind %q, expected mission or scout", args[i])
			}
		case "--model":
			if i+1 >= len(args) {
				return "", "", "", "", "", fmt.Errorf("--model requires a value")
			}
			i++
			model = args[i]
		case "--profile":
			if i+1 >= len(args) {
				return "", "", "", "", "", fmt.Errorf("--profile requires a value (see '%s models')", cmdname.Name)
			}
			i++
			profile = args[i]
		case "--effort":
			if i+1 >= len(args) {
				return "", "", "", "", "", fmt.Errorf("--effort requires a value")
			}
			i++
			effort = args[i]
		default:
			promptParts = append(promptParts, args[i])
		}
	}
	if len(promptParts) == 0 {
		return "", "", "", "", "", fmt.Errorf("missing prompt")
	}
	return strings.Join(promptParts, " "), kind, model, effort, profile, nil
}

// runDispatch creates the task and runs it. harness is the name the chosen
// profile resolved to ("" means claude); it is recorded on the task as the
// harness its soldier, and later its re-dispatch and its tribunal, run on.
func runDispatch(projectDir, vexillumHome, workspaceID, prompt string, kind state.Kind, model, effort, harness string, client herdr.Client, stdout, stderr io.Writer) int {
	return runDispatchWithFallback(projectDir, vexillumHome, workspaceID, prompt, kind, "", model, effort, harness, nil, client, stdout, stderr)
}

func runDispatchWithFallback(projectDir, vexillumHome, workspaceID, prompt string, kind state.Kind, profile, model, effort, harness string, fallbacks []state.FallbackCandidate, client herdr.Client, stdout, stderr io.Writer) int {
	if !scaffold.ProjectInitialized(projectDir) {
		fmt.Fprintln(stderr, cmdname.Name+": project not initialized, run '"+cmdname.Name+" init' first")
		return 1
	}
	if harness == "" {
		harness = soldier.HarnessClaude
	}
	if _, err := soldier.HarnessFor(harness); err != nil {
		fmt.Fprintln(stderr, cmdname.Name+":", err)
		return 1
	}

	task, err := state.New(kind, prompt)
	if err != nil {
		fmt.Fprintf(stderr, cmdname.Name+": creating task: %v\n", err)
		return 1
	}
	task.Profile = profile
	task.Model = model
	task.Effort = effort
	task.Harness = harness
	task.FallbackChain = fallbacks
	// Detected now and recorded, so everything later that drives this soldier
	// (re-dispatch, prompt, decide, the tribunal) uses the same generation of
	// the CLI, whatever is installed by then.
	major, version, err := soldier.DetectHarnessVersion(harness)
	if err != nil {
		fmt.Fprintln(stderr, cmdname.Name+":", err)
		return 1
	}
	task.HarnessMajor = major
	task.HarnessVersion = version

	return acquireAndRunInHerdr(projectDir, vexillumHome, workspaceID, task, client, stdout, stderr)
}
