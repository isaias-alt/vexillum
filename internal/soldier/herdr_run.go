package soldier

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/isaias-alt/vexillum/internal/camp"
	"github.com/isaias-alt/vexillum/internal/cmdname"
	"github.com/isaias-alt/vexillum/internal/herdr"
	"github.com/isaias-alt/vexillum/internal/pause"
	"github.com/isaias-alt/vexillum/internal/project"
	"github.com/isaias-alt/vexillum/internal/report"
	"github.com/isaias-alt/vexillum/internal/settle"
	"github.com/isaias-alt/vexillum/internal/state"
)

const (
	// quickSettleTimeoutMS is the upper bound of a short probe, not the
	// soldier's real work budget: "did this settle fast" (a trivial
	// prompt), not "wait for it to finish". The probe stops at the first
	// state in probeStates, so it ends as soon as the soldier is seen
	// working and this bound is only reached when herdr reports none of
	// them (an unknown status). A real task almost always outlives the
	// probe and hands off to internal/sentinel's polling instead - see
	// RunInHerdr.
	quickSettleTimeoutMS    = 15 * 1000 // 15 seconds
	defaultReadLines        = 500
	trustDialogSettleWindow = 15 * time.Second
	trustDialogPollInterval = 200 * time.Millisecond

	paneBusyMaxAttempts = 5
	paneBusyRetryDelay  = 500 * time.Millisecond

	// promptStalledMaxAttempts/promptStalledRetryDelay retry a prompt
	// submission that herdr reports as agent_prompt_stalled - a startup
	// race, not a real failure (see herdr.IsStalled's doc comment for
	// the live evidence: the pane's prompt line reads back empty after
	// the first attempt, and a plain retry resolves it).
	promptStalledMaxAttempts = 3
	promptStalledRetryDelay  = 500 * time.Millisecond

	notReadyPollInterval = 500 * time.Millisecond
)

// probeStates are the states a quick probe (a prompt or a wait that is not a
// wait for the soldier's work to finish) stops at: idle, done and blocked are
// a settle, working means the soldier took the prompt and is at it. Without
// working herdr sleeps to the probe's timeout whenever the soldier is busy,
// which is the normal case.
var probeStates = []string{"idle", "done", "blocked", "working"}

// ProbeStates returns the states a quick probe stops at, for callers outside
// this package that bound their own "herdr agent prompt --wait" the same way
// (the sentinel's OpenCode injector).
func ProbeStates() []string {
	return append([]string(nil), probeStates...)
}

// errStillWorking is what a probe that stopped on "working" reports. It has
// herdr's timeout code on purpose: a probe that outlasts its window and one
// that sees the soldier at work mean the same to every caller (the task stays
// Running and the sentinel records the eventual settle), so they share the
// herdr.IsTimeout branch.
var errStillWorking = &herdr.APIError{Code: "timeout", Message: "the soldier is working"}

// probeResult turns a probe that stopped on "working" into errStillWorking,
// and returns every other outcome unchanged.
func probeResult(status string, err error) (string, error) {
	if err == nil && status == "working" {
		return "", errStillWorking
	}
	return status, err
}

// waitProbe is client.AgentWait as a quick probe: it stops at the first of
// probeStates, with a working soldier reported as errStillWorking.
func waitProbe(client herdr.Client, name string) (string, error) {
	return probeResult(client.AgentWait(name, probeStates, quickSettleTimeoutMS))
}

// notReadyPollWindow is how long startAgent keeps asking herdr whether an
// agent that failed to start with agent_not_ready came up after all. herdr
// reports that error when it did not see the agent ready within its own
// start timeout, which a dialog explains but a slow start does too: an
// OpenCode TUI was seen to return it and be up and answering a minute later.
// A variable so tests can shorten it.
var notReadyPollWindow = 60 * time.Second

// RunInHerdr runs task's prompt through a real, interactive session of the
// task's harness (Harness, Claude Code by default) in a herdr pane inside c, instead of a one-shot background
// process - the soldier is visible and attachable, not silent in the
// background.
//
// It returns quickly, not once the soldier's work is done: it submits
// the prompt and only waits out a short quick-settle probe
// (quickSettleTimeoutMS). If the soldier is still going after that
// (the normal case for real work), the task is left Running and
// RunInHerdr returns successfully - internal/sentinel's polling is what
// detects and records its eventual settlement, not this function.
//
// The soldier runs with --dangerously-skip-permissions: it has full host
// access under the invoking OS user - there is no container, chroot, or
// other OS-level sandbox. The camp's git worktree isolation only bounds
// where a soldier's commits can land, not what its process can read,
// write, or exfiltrate elsewhere on the machine (credentials, SSH keys,
// a sibling project's .env, etc.). The real safety control is the
// landing approval step (camp.Land): nothing a soldier does reaches the
// project's real history until a human explicitly approves it - not a
// permission prompt mid-task. Stopping to ask about every tool call
// would mean going to each soldier's pane individually to unblock it,
// which defeats having one commander as the single point of contact. A
// soldier can still end up StatusBlocked if Claude Code asks a genuine
// clarifying question (herdr's "blocked" also covers that, not just
// permission prompts) - just far less often now. Never dispatch a
// soldier against a prompt, repository, or machine where reading
// sensitive host state would be a problem.
//
// workspaceID is the herdr workspace to create the soldier's tab in -
// normally the caller's own $HERDR_WORKSPACE_ID, since vexillum expects
// to be dispatched from within a herdr-managed session.
func RunInHerdr(vexillumHome, workspaceID string, task state.Task, c camp.Camp, client herdr.Client) (state.Task, error) {
	projectRoot, err := project.Root(vexillumHome, c.ProjectDir)
	if err != nil {
		return task, fmt.Errorf("resolving project root: %w", err)
	}
	return RunInHerdrAtRoot(projectRoot, workspaceID, task, c, client)
}

// RunInHerdrAtRoot is RunInHerdr when the caller already holds the resolved
// projectRoot (~/.vexillum/projects/<key>), such as sentinel failover reusing
// an existing clean camp without knowing the original checkout directory.
func RunInHerdrAtRoot(projectRoot, workspaceID string, task state.Task, c camp.Camp, client herdr.Client) (state.Task, error) {

	// Resolved before anything is created, so a task naming a harness this
	// build cannot drive fails here and not halfway through a launch.
	harness, err := HarnessForTask(task)
	if err != nil {
		return task, fmt.Errorf("resolving task harness: %w", err)
	}
	launch, err := harness.Launch(task)
	if err != nil {
		return task, fmt.Errorf("preparing the soldier launch: %w", err)
	}

	// The files an older vexillum's launch left in this camp go first, so that
	// anything still there is the project's own, and so a camp reused by a
	// harness that writes none is not left carrying another's config.
	retractProvisioned(c.Path)

	launchArgs := append([]string(nil), launch.Args...)

	// A harness that needs a running service to prepare the launch (OpenCode
	// 2.x: a session on the task's model) does it now, before the tab exists,
	// so a failure leaves nothing to clean up. The session is recorded on the
	// task at once: whatever fails later, a re-dispatch reuses it.
	if launch.Prepare != nil {
		prepared, err := launch.Prepare(c.Path)
		if err != nil {
			return task, fmt.Errorf("preparing the soldier launch: %w", err)
		}
		launchArgs = append(launchArgs, prepared.Args...)
		if prepared.SessionID != "" && prepared.SessionID != task.HarnessSession {
			task.HarnessSession = prepared.SessionID
			saved, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
				current.HarnessSession = prepared.SessionID
			})
			if err != nil {
				return task, fmt.Errorf("recording the soldier's session: %w", err)
			}
			task = saved
		}
	}

	// A harness with an extension of vexillum's own (Pi's ask_user) gets it
	// installed and loaded; written before the tab exists, so a failure
	// leaves nothing to clean up.
	if ext, ok := harness.(ExtensionHarness); ok {
		extra, err := ext.LaunchArgs(projectRoot, task)
		if err != nil {
			return task, fmt.Errorf("preparing the soldier's extension: %w", err)
		}
		launchArgs = append(launchArgs, extra...)
	}

	// Under the hc backend herdr-core reads a status from the OSC 7501 the
	// agent prints, and a harness that prints none (OpenCode) gets a reporter
	// of vexillum's own through its environment. The herdr TUI has its own
	// integration for that, so a second reporter there would be pointless.
	// Redispatch comes through here too, so it is launched the same way.
	launchEnv := launch.Env
	if reporter, ok := harness.(StatusReporterHarness); ok && herdr.RecordedBackend(client) == herdr.BackendHC {
		extra, err := reporter.ReporterEnv(projectRoot)
		if err != nil {
			return task, fmt.Errorf("preparing the soldier's status reporter: %w", err)
		}
		launchEnv = cloneEnv(launch.Env)
		for k, v := range extra {
			launchEnv[k] = v
		}
	}

	agentName := herdrAgentName(task)

	tabID, paneID, err := client.CreateTab(workspaceID, c.Path, agentName, envList(launchEnv)...)
	if err != nil {
		return task, fmt.Errorf("creating herdr tab for camp: %w", err)
	}

	task.CampSlot = c.Slot
	task.CampPath = c.Path
	task.CampBranch = c.Branch
	task.CampBase = c.Base
	task.HerdrWorkspaceID = workspaceID
	task.HerdrTabID = tabID
	task.HerdrPaneID = paneID
	task.HerdrAgentName = agentName
	task.Backend = herdr.RecordedBackend(client)
	task.Status = state.StatusRunning
	task.UpdatedAt = time.Now().UTC()
	saved, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
		current.CampSlot = task.CampSlot
		current.CampPath = task.CampPath
		current.CampBranch = task.CampBranch
		current.CampBase = task.CampBase
		current.HerdrWorkspaceID = task.HerdrWorkspaceID
		current.HerdrTabID = task.HerdrTabID
		current.HerdrPaneID = task.HerdrPaneID
		current.HerdrAgentName = task.HerdrAgentName
		current.Backend = task.Backend
		current.Status = task.Status
		current.UpdatedAt = task.UpdatedAt
	})
	if err != nil {
		return task, fmt.Errorf("persisting running state: %w", err)
	}
	task = saved

	// A backend that marks its terminals with the task that owns them (the hc
	// one) does it now that the task records the terminal, so a failure here
	// is a failed task like any later one and the terminal can be struck.
	if binder, ok := client.(herdr.TaskBinder); ok {
		if err := binder.BindTask(paneID, task.ID); err != nil {
			return failHerdrTask(projectRoot, task, fmt.Errorf("marking the soldier's terminal: %w", err))
		}
	}

	agentName, err = startAgent(client, harness, agentName, task.ID, paneID, launchArgs)
	if err != nil {
		return failHerdrTask(projectRoot, task, err)
	}
	if agentName != task.HerdrAgentName {
		// The candidate name collided with another live agent (two
		// prompts producing the same slug); startAgent fell back to a
		// disambiguated one. Persist the name that's actually live.
		task.HerdrAgentName = agentName
		task.UpdatedAt = time.Now().UTC()
		saved, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
			current.HerdrAgentName = task.HerdrAgentName
			current.UpdatedAt = task.UpdatedAt
		})
		if err != nil {
			return task, fmt.Errorf("persisting disambiguated agent name: %w", err)
		}
		task = saved
	}

	// Mark the moment submission actually starts, not just when the task
	// was first marked Running above - startAgent can itself take a
	// while (the workspace trust dialog alone allows up to
	// trustDialogSettleWindow). internal/sentinel.Tick anchors its own
	// settle-race grace period to this timestamp, and an earlier one
	// would leave that guard covering the wrong window on a slow start.
	task.UpdatedAt = time.Now().UTC()
	saved, err = updateTask(projectRoot, task.ID, func(current *state.Task) {
		current.UpdatedAt = task.UpdatedAt
	})
	if err != nil {
		return task, fmt.Errorf("persisting pre-prompt state: %w", err)
	}
	task = saved

	// Submit the prompt and probe briefly for a fast settle - not a full
	// wait for completion. Dispatch never blocks on the whole task: the
	// sentinel is the supervisor that follows it to the end. Blocking here for
	// the soldier's whole real task (previously up to 10 minutes) was
	// exactly why internal/sentinel could never win the race for it: by
	// the time the sentinel's next poll ran, dispatch had already
	// written the final status itself. A short timeout means dispatch
	// only self-reports for genuinely trivial prompts; anything real is
	// handed off to the sentinel, which already polls every Running task
	// (see internal/sentinel.Tick).
	promptText := task.Prompt
	if task.Kind == state.KindScout {
		// Only a scout gets told to write a report - a mission's
		// deliverable is the PR/merge itself, never a report.md (see
		// internal/report's package doc: report.md belongs to scouts
		// alone, and a ship never needs one). The instruction is appended to what's actually
		// submitted, not stored back onto task.Prompt: task.Prompt stays
		// the general's original ask, since 'vx redispatch' reuses
		// it verbatim and would otherwise accumulate a new copy of this
		// suffix on every re-dispatch.
		promptText += scoutReportInstructions(report.Path(projectRoot, task.HerdrAgentName, task.ID))
	} else {
		// A mission's deliverable is commits on its branch (the sentinel's
		// completion signal for it), so the prompt says exactly that, plus
		// the closing line a reader of the pane looks for.
		promptText += missionDeliverableInstructions(task.CampBranch, task.CampBase)
	}
	// Every soldier - mission or scout - gets the pause-declaration
	// instructions, same reasoning as above about never mutating
	// task.Prompt itself: background-and-pause is legitimate for either
	// kind (internal/pause's package doc), and internal/sentinel refuses
	// to trust an idle turn as done without either this or the kind's own
	// strong completion signal.
	promptText += pauseInstructions(pause.Path(projectRoot, task.HerdrAgentName))
	promptText += needsDecisionInstructions(harness)
	status, err := promptWithStalledRetry(client, agentName, promptText, quickSettleTimeoutMS)
	submittedAt := time.Now().UTC()
	if err != nil {
		if herdr.IsTimeout(err) {
			// Not a failure: the soldier is working (or still going past
			// the quick probe window), which is the normal case for real
			// work. The task stays Running (already persisted above) -
			// the sentinel owns detecting and recording its eventual
			// settlement. herdr returned, so the prompt was delivered:
			// that is recorded, and it is what tells the sentinel this
			// dispatch did not die before submitting.
			saved, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
				current.PromptSubmittedAt = submittedAt
			})
			if err != nil {
				return task, fmt.Errorf("recording the prompt as submitted: %w", err)
			}
			return saved, nil
		}
		if herdr.IsNotRunning(err) {
			// The pane closed while herdr was waiting on it (confirmed
			// via herdr's own CHANGELOG - see herdr.IsNotRunning's doc
			// comment), not a startup timing blip like IsStalled - there's
			// nothing left to retry against. A clear, specific message
			// here means the commander doesn't have to infer what
			// happened from a raw herdr error string; a fresh dispatch
			// starts a new camp/pane regardless, so there's nothing to
			// recover in this one.
			return failHerdrTask(projectRoot, task, fmt.Errorf("the soldier's herdr pane closed before it could be prompted (not something vexillum did) - safe to redispatch: %w", err))
		}
		return failHerdrTask(projectRoot, task, fmt.Errorf("prompting soldier: %w", err))
	}

	output, readErr := client.AgentRead(agentName, defaultReadLines)
	if readErr == nil {
		task.Output = output
	}

	// Check for deterministic harness unavailability (quota, billing, auth,
	// rate limit) before corroborating status, so a quota banner marked
	// "blocked" by herdr (OpenCode 2.2.7) or an immediate idle exit on auth
	// error never settles as a false Blocked (nil Decision) or false Done.
	strongDone := false
	if MapAgentStatus(status) == state.StatusDone {
		if strong, _, serr := settle.HasCompletionSignal(projectRoot, task); serr == nil && strong {
			strongDone = true
		}
	}
	if !strongDone {
		visible, _ := client.AgentReadVisible(agentName)
		if failure := ClassifyTaskFailure(task, visible, task.Output, time.Now()); failure != nil {
			task.Status = state.StatusFailed
			task.Failure = failure
			task.Decision = nil
			if strings.TrimSpace(task.Output) == "" && strings.TrimSpace(visible) != "" {
				task.Output = visible
				readErr = nil
			}
		}
	}

	if task.Failure == nil {
		task.Status = corroboratedStatus(projectRoot, task, status)
		if task.Status == state.StatusBlocked {
			task.Decision = blockedDecision(projectRoot, client, task, agentName, status, task.Output)
		}
	}
	saved, err = updateTask(projectRoot, task.ID, func(current *state.Task) {
		current.PromptSubmittedAt = submittedAt
		applySettled(current, task, readErr == nil)
	})
	if err != nil {
		return task, fmt.Errorf("persisting final state: %w", err)
	}
	return saved, nil
}

// updateTask applies apply to the task's record as it is on disk right now,
// under the tasks lock (state.Update), and returns the record as saved. apply
// sets only the fields its caller owns, so a write the sentinel or another vx
// command made since the caller loaded its copy is kept, not overwritten with
// that copy. apply runs with the lock held: it must stay short, so anything
// that needs herdr, git or the filesystem is computed before the call.
func updateTask(projectRoot, id string, apply func(*state.Task)) (state.Task, error) {
	var saved state.Task
	_, err := state.Update(projectRoot, id, func(current *state.Task) (bool, error) {
		apply(current)
		saved = *current
		return true, nil
	})
	return saved, err
}

// applySettled writes a settle's outcome onto current: the status, the
// transcript when it was read (outputRead), the question when the soldier
// settled blocked, and the time. The outcome itself (settled) was worked out
// before the lock was taken.
func applySettled(current *state.Task, settled state.Task, outputRead bool) {
	if outputRead {
		current.Output = settled.Output
	}
	current.Status = settled.Status
	current.Failure = settled.Failure
	if settled.Status == state.StatusBlocked {
		current.Decision = settled.Decision
	}
	current.UpdatedAt = time.Now().UTC()
}

// blockedDecision picks the right extractor for a task that just settled
// StatusBlocked, depending on why: liveStatus == "blocked" means herdr's
// own classifier caught it (almost always Claude Code's AskUserQuestion
// modal - see ResolveBlockedDecision); anything else means
// corroboratedStatus escalated an apparently-idle/done turn to Blocked
// because of a needs-decision: line (ExtractNeedsDecisionSignal) instead.
// The final fallback is defensive only - corroboratedStatus should never
// return StatusBlocked without one of the above being true - but a
// genuinely blocked task must never end up with a nil Decision.
func blockedDecision(projectRoot string, client herdr.Client, task state.Task, agentName, liveStatus, output string) *state.Decision {
	if MapAgentStatus(liveStatus) == state.StatusBlocked {
		return ResolveBlockedDecisionForTask(projectRoot, task, client, agentName, output)
	}
	if d, found := FinalTurnNeedsDecision(task, output); found {
		return d
	}
	return ExtractDecision(output)
}

// AnswerBlocked delivers answer to a blocked task's still-open herdr pane,
// records it against task.Decision, and updates task's status from whatever
// the soldier does next. The caller (internal/cli.Decide) is responsible
// for confirming task is actually StatusBlocked before calling in; this
// only ever touches the live pane and persists the result.
//
// A modal-shaped Decision (task.Decision.Kind == state.DecisionKindModal,
// see ParseAskUserQuestionModal) is answered with a single raw key press -
// the resolved option's rendered number, via client.AgentSendKeys - instead
// of a plain-text prompt submission, unless answer resolves specifically to
// the auto-injected "Type something." option (see resolveModalAnswer).
// A Decision recorded from a Pi soldier's ask_user tool
// (state.DecisionKindAsk) is answered through the file that tool waits on
// (answerAsk). Every other Decision is answered exactly as before this
// existed: plain text through the same client.AgentPrompt path RunInHerdr
// uses for a task's original prompt. An OpenCode task is the exception that
// checks the pane first (answerOpenCodeBlocked): if it is blocked on one of
// OpenCode's own screens the answer is keys or a refusal, and only a pane
// that is not blocked gets the plain text.
//
// Mirrors RunInHerdr's own quick-settle probe either way: a fast
// idle/done/blocked settlement is reflected immediately, otherwise the task
// is left Running for the sentinel to pick up the eventual settle - exactly
// as if this were a fresh prompt submission, because functionally it is
// one.
//
// If the pane itself is gone (herdr's agent_not_running - the task was
// actually Interrupted, not Blocked, and vexillum just hadn't observed that
// yet), AnswerBlocked marks the task Interrupted itself rather than leaving
// it stranded as Blocked forever: internal/sentinel never polls a Blocked
// task, so nothing else would ever catch this. The caller should point the
// general at 'vx redispatch' instead.
func AnswerBlocked(projectRoot string, task state.Task, answer string, client herdr.Client) (state.Task, error) {
	if task.Decision != nil && task.Decision.Kind == state.DecisionKindAsk {
		return answerAsk(projectRoot, task, answer, client)
	}
	if task.Harness == HarnessOpenCode {
		// The pane is looked at first: an OpenCode pane blocked on a screen is
		// answered with keys or not at all, never with typed text.
		if result, handled, err := answerOpenCodeBlocked(projectRoot, task, answer, client); handled {
			return result, err
		}
	}
	if task.Decision != nil && task.Decision.Kind == state.DecisionKindModal {
		if n, label, ok := resolveModalAnswer(task.Decision.Options, answer); ok && label != optionTypeSomething {
			if err := client.AgentSendKeys(task.HerdrAgentName, strconv.Itoa(n)); err != nil {
				return task, fmt.Errorf("selecting option %d on the soldier's pane: %w", n, err)
			}
			status, err := waitProbe(client, task.HerdrAgentName)
			// The amendment names the option, not the digit the general may
			// have typed: "1" means nothing to the tribunal.
			return finishAnswerBlocked(projectRoot, task, answer, label, status, err, client)
		}
		// Either the answer didn't confidently resolve to a rendered
		// option, or it resolved to "Type something." - either way this
		// falls through to plain text submission below, same as every
		// prose-shaped Decision.
	}

	status, err := promptWithStalledRetry(client, task.HerdrAgentName, answer, quickSettleTimeoutMS)
	return finishAnswerBlocked(projectRoot, task, answer, answer, status, err, client)
}

// DismissBlocked clears a task that was marked blocked by mistake (a false
// positive of the needs-decision: line or the blocked classifier) without
// delivering anything to its soldier: no prompt, no key press. The caller
// (internal/cli.Decide) confirms task is StatusBlocked first.
//
// The soldier's live herdr status decides what the task becomes: still
// working means Running, for the sentinel to track as usual; idle or done
// is settled the same way a fresh settle is (corroboratedStatus); a pane
// that is actually blocked is refused, since that question is real and
// needs an answer; a pane that is gone marks the task Interrupted, as
// AnswerBlocked does. The old question stays on the task, flagged
// Dismissed and with AnsweredAt set, so its line in the pane's scrollback
// cannot block the task a second time (FinalTurnNeedsDecision).
func DismissBlocked(projectRoot string, task state.Task, client herdr.Client) (state.Task, error) {
	if task.HerdrAgentName == "" {
		return task, fmt.Errorf("task %s has no herdr agent to check", task.ID)
	}

	live, err := client.AgentStatus(task.HerdrAgentName)
	if err != nil {
		if herdr.IsNotFound(err) || herdr.IsNotRunning(err) {
			saved, saveErr := markInterrupted(projectRoot, task.ID, "[vexillum] this soldier's herdr pane is gone - marked interrupted. Use '"+cmdname.Name+" redispatch' instead.")
			if saveErr != nil {
				return task, fmt.Errorf("persisting interrupted task (after: %v): %w", err, saveErr)
			}
			task = saved
			return task, fmt.Errorf("the soldier's herdr pane is gone - marked interrupted, use '"+cmdname.Name+" redispatch' instead: %w", err)
		}
		return task, fmt.Errorf("reading the soldier's live status: %w", err)
	}
	if MapAgentStatus(live) == state.StatusBlocked {
		return task, fmt.Errorf("the soldier's pane is really blocked on a question - answer it with '%s decide %s <answer>'", cmdname.Name, task.ID)
	}

	// Flagged on this copy first: corroboratedStatus reads the flag, so the
	// line that blocked the task cannot block it again.
	if task.Decision != nil {
		task.Decision.Dismissed = true
		task.Decision.AnsweredAt = time.Now().UTC()
	}
	outputRead := false
	if live == "working" {
		task.Status = state.StatusRunning
	} else {
		if output, readErr := client.AgentRead(task.HerdrAgentName, defaultReadLines); readErr == nil {
			task.Output = output
			outputRead = true
		}
		task.Status = corroboratedStatus(projectRoot, task, live)
	}
	saved, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
		if current.Decision != nil {
			current.Decision.Dismissed = true
			current.Decision.AnsweredAt = time.Now().UTC()
		}
		if outputRead {
			current.Output = task.Output
		}
		current.Status = task.Status
		current.UpdatedAt = time.Now().UTC()
		current.IdleUnconfirmedSince = time.Time{}
		current.AgentNotFoundSince = time.Time{}
		current.PauseSeenAt = time.Time{}
	})
	if err != nil {
		return task, fmt.Errorf("persisting dismissed task: %w", err)
	}
	return saved, nil
}

// Reprompt sends text to a soldier that already settled (done, or
// unconfirmed) and whose herdr pane is still open, and puts the task back to
// Running so its next settle is a transition internal/sentinel records and
// wakes the commander for. Without it, a soldier re-prompted by hand
// ("herdr agent prompt") finishes a second time with no transition and no
// wake. The caller (internal/cli.Reprompt) confirms the status and that the
// camp is still leased before calling in.
//
// task is persisted as Running before the prompt goes out, so the sentinel
// can never see a stale pre-prompt status for it, and restored exactly as it
// was if the prompt cannot be delivered. The prompt is also recorded as an
// amendment on the task (state.Task.Amendments) in that same write, so the
// tribunal counts it as part of the mission's intent; a prompt that was never
// delivered leaves no amendment behind. Like RunInHerdr and AnswerBlocked
// it only probes briefly for a fast settle (quickSettleTimeoutMS); anything
// longer is left Running for the sentinel to record. text is delivered
// verbatim: the soldier already has the pause and needs-decision conventions
// from its original prompt.
func Reprompt(projectRoot string, task state.Task, text string, client herdr.Client) (state.Task, error) {
	now := time.Now().UTC()
	// before is the record as it was on disk when it went Running, which is
	// what a prompt that cannot be delivered restores.
	var before state.Task
	running, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
		before = *current
		current.AddAmendment(state.AmendmentSourcePrompt, text, now)
		current.Status = state.StatusRunning
		current.UpdatedAt = now
		current.IdleUnconfirmedSince = time.Time{}
		current.AgentNotFoundSince = time.Time{}
		current.PauseSeenAt = time.Time{}
	})
	if err != nil {
		return task, fmt.Errorf("persisting running state: %w", err)
	}
	task = running

	status, err := promptWithStalledRetry(client, task.HerdrAgentName, text, quickSettleTimeoutMS)
	if err != nil && !herdr.IsTimeout(err) {
		if _, saveErr := updateTask(projectRoot, task.ID, func(current *state.Task) {
			restoreAfterFailedPrompt(current, before, now)
		}); saveErr != nil {
			return before, fmt.Errorf("restoring task after a failed prompt (%v): %w", err, saveErr)
		}
		if herdr.IsNotRunning(err) || herdr.IsNotFound(err) {
			return before, fmt.Errorf("the soldier's herdr pane is gone, there is nothing to prompt: %w", err)
		}
		return before, fmt.Errorf("prompting soldier: %w", err)
	}
	if err != nil {
		// Timeout: still working past the quick probe - the normal case for
		// real work. The task stays Running (already persisted above) and
		// the sentinel owns recording its eventual settle.
		return task, nil
	}

	output, readErr := client.AgentRead(task.HerdrAgentName, defaultReadLines)
	if readErr == nil {
		task.Output = output
	}
	task.Status = corroboratedStatus(projectRoot, task, status)
	if task.Status == state.StatusBlocked {
		task.Decision = blockedDecision(projectRoot, client, task, task.HerdrAgentName, status, task.Output)
	}
	saved, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
		applySettled(current, task, readErr == nil)
	})
	if err != nil {
		return task, fmt.Errorf("persisting final state: %w", err)
	}
	return saved, nil
}

// restoreAfterFailedPrompt takes back what Reprompt wrote when the prompt it
// recorded could not be delivered: the amendment, and the Running status with
// its timers, as they were in before. The amendment is the one added at the
// given time; one a concurrent writer added since stays. The status and timers
// are put back only while the record is still the Running that Reprompt wrote:
// if the sentinel has moved it since (marking it interrupted because the pane
// is gone, say), that is the newer truth and stays.
func restoreAfterFailedPrompt(current *state.Task, before state.Task, at time.Time) {
	isOurs := func(a state.Amendment) bool {
		return a.Source == state.AmendmentSourcePrompt && a.At.Equal(at)
	}
	if n := len(current.Amendments); n > 0 && isOurs(current.Amendments[n-1]) {
		// Ours is the newest: the list goes back to exactly what it was,
		// including an oldest amendment the cap pushed out.
		current.Amendments = before.Amendments
	} else {
		kept := current.Amendments[:0:0]
		for _, a := range current.Amendments {
			if !isOurs(a) {
				kept = append(kept, a)
			}
		}
		current.Amendments = kept
	}
	if current.Status != state.StatusRunning || !current.UpdatedAt.Equal(at) {
		return
	}
	current.Status = before.Status
	current.UpdatedAt = before.UpdatedAt
	current.IdleUnconfirmedSince = before.IdleUnconfirmedSince
	current.AgentNotFoundSince = before.AgentNotFoundSince
	current.PauseSeenAt = before.PauseSeenAt
}

// finishAnswerBlocked is AnswerBlocked's shared tail, once the answer has
// actually been delivered - by AgentSendKeys+AgentWait for a modal-shaped
// Decision's digit-select path, or by AgentPrompt (via
// promptWithStalledRetry) for every other Decision. settleErr is whatever
// that delivery's own settle-wait returned (an APIError from AgentWait or
// AgentPrompt alike - both share the same settled-state error vocabulary,
// see herdr.IsNotRunning's own doc comment).
//
// answer is what the general typed and is stored on the decision; chosen is
// what that answer amounts to (the option's label for a modal pick, answer
// itself otherwise) and is what gets recorded as an amendment, with the
// question it answered, once the answer is known to have been delivered.
func finishAnswerBlocked(projectRoot string, task state.Task, answer, chosen, status string, settleErr error, client herdr.Client) (state.Task, error) {
	if settleErr != nil {
		if herdr.IsNotRunning(settleErr) {
			saved, saveErr := markInterrupted(projectRoot, task.ID, "[vexillum] this soldier's herdr pane was already gone by the time its answer could be delivered - marked interrupted. Use '"+cmdname.Name+" redispatch' instead.")
			if saveErr != nil {
				return task, fmt.Errorf("persisting interrupted task (after: %v): %w", settleErr, saveErr)
			}
			task = saved
			return task, fmt.Errorf("the soldier's herdr pane is gone (not something vexillum did) - marked interrupted, use '"+cmdname.Name+" redispatch' instead: %w", settleErr)
		}
		if !herdr.IsTimeout(settleErr) {
			return task, fmt.Errorf("delivering answer to soldier: %w", settleErr)
		}
		// Timeout: still working past the quick-settle probe - the normal
		// case for real work, same as a fresh dispatch's own probe.
		// settleErr stays set so the status branch below leaves this task
		// Running.
	}

	output, readErr := client.AgentRead(task.HerdrAgentName, defaultReadLines)
	if readErr == nil {
		task.Output = output
	}

	// Worked out before the lock is taken: the amendment names the question
	// this answer was given to, which the settle below may replace.
	amendment := decisionAmendmentText(task.Decision, chosen)

	// newDecision is the question the soldier settled back into, if any; it
	// replaces the answered one.
	var newDecision *state.Decision
	if settleErr == nil {
		task.Status = MapAgentStatus(status)
		if _, notOver := settle.TurnNotOver(task.Output); notOver && task.Status == state.StatusDone {
			// Same as corroboratedStatus: not the last turn yet.
			task.Status = state.StatusRunning
		}
		if task.Status == state.StatusBlocked {
			// Settled straight back into another question - extract it
			// the same way a fresh block does, so the general sees the
			// new question, not the one they just answered.
			if d := ResolveBlockedDecisionForTask(projectRoot, task, client, task.HerdrAgentName, task.Output); d != nil {
				newDecision = d
			}
		}
	} else {
		task.Status = state.StatusRunning
	}
	saved, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
		now := time.Now().UTC()
		if readErr == nil {
			current.Output = task.Output
		}
		if current.Decision != nil {
			current.Decision.Answer = answer
			current.Decision.AnsweredAt = now
		}
		current.AddAmendment(state.AmendmentSourceDecide, amendment, now)
		current.Status = task.Status
		if newDecision != nil {
			current.Decision = newDecision
		}
		current.UpdatedAt = now
	})
	if err != nil {
		return task, fmt.Errorf("persisting answered task: %w", err)
	}
	return saved, nil
}

// markInterrupted records that a task's herdr pane is gone: it moves the task
// to interrupted and appends note to its transcript. Both are applied to the
// record as it is on disk now, so the transcript the sentinel kept up to date
// is added to, not replaced.
func markInterrupted(projectRoot, id, note string) (state.Task, error) {
	return updateTask(projectRoot, id, func(current *state.Task) {
		current.Status = state.StatusInterrupted
		current.UpdatedAt = time.Now().UTC()
		if current.Output != "" {
			current.Output += "\n\n"
		}
		current.Output += note
	})
}

// maxAmendmentQuestionRunes bounds the question quoted in a decide amendment,
// so a long question cannot crowd out the answer inside the amendment cap.
const maxAmendmentQuestionRunes = 300

// decisionAmendmentText is the text recorded as an amendment for an answer
// to d: the answer, prefixed with the question it answered when known, since
// a bare "Use Auth0" says little to a reviewer reading it later.
func decisionAmendmentText(d *state.Decision, chosen string) string {
	chosen = strings.TrimSpace(chosen)
	if chosen == "" || d == nil || strings.TrimSpace(d.Question) == "" {
		return chosen
	}
	question := strings.Join(strings.Fields(d.Question), " ")
	if runes := []rune(question); len(runes) > maxAmendmentQuestionRunes {
		question = string(runes[:maxAmendmentQuestionRunes]) + "..."
	}
	return fmt.Sprintf("Asked %q, the general answered: %s", question, chosen)
}

const (
	agentNamePrefix = "vx-"
	agentNameMaxLen = 32
)

// StrikeInHerdr strikes c, returning it to the camp pool (camp.Strike -
// never a dirty or unlanded camp, never the wrong owner) and, only once that
// succeeds, closes the soldier's herdr tab. That happens at the same
// moment as the worktree return, not when the soldier's turn merely
// finishes. Committed work must be landed before the worktree is
// returned, and cleanup closes only the exact pane recorded for the task.
// If camp.Strike refuses, the pane is left open - there's still
// something worth looking at.
func StrikeInHerdr(task state.Task, c camp.Camp, client herdr.Client) error {
	_, err := StrikeInHerdrWith(task, c, client, camp.StrikeOptions{})
	return err
}

// StrikeInHerdrWith is StrikeInHerdr with camp.StrikeOptions, returning
// what a Discard strike threw away.
//
// Closing the tab is best effort for a tab herdr no longer has (a soldier
// stopped by hand): that never fails the strike. A slot already released by
// an earlier strike (camp.ErrNotLeased) is not an error either, the strike
// just carries on to the pane; a slot leased to another task still is. Any
// other herdr error comes back as a *PaneCloseError, after the slot was
// released, so the caller can still close the task record.
func StrikeInHerdrWith(task state.Task, c camp.Camp, client herdr.Client, opts camp.StrikeOptions) (camp.StrikeReport, error) {
	report, err := camp.StrikeWith(c, task.ID, opts)
	if err != nil && !errors.Is(err, camp.ErrNotLeased) {
		return report, err
	}
	if task.HerdrTabID == "" {
		return report, nil
	}
	if err := client.TabClose(task.HerdrTabID); err != nil && !herdr.IsTabGone(err) {
		return report, &PaneCloseError{Err: err}
	}
	return report, nil
}

// PaneCloseError is a strike whose camp was already returned to the pool but
// whose herdr tab could not be closed. Striking again retries the close.
type PaneCloseError struct{ Err error }

func (e *PaneCloseError) Error() string { return "closing soldier pane: " + e.Err.Error() }
func (e *PaneCloseError) Unwrap() error { return e.Err }

// DiscardInHerdr is StrikeInHerdr's destructive counterpart: it
// throws away c (camp.Discard - a dead soldier's dirty,
// possibly unlanded worktree) instead of insisting it's clean and
// landed, then closes whatever herdr tab the task still had recorded.
// The tab close is best-effort: a task reaching this point is normally
// Interrupted precisely because its herdr agent is already gone, so a
// TabClose error here is reported but never blocks the caller from
// proceeding to re-dispatch - there's nothing left to clean up on
// herdr's side either way.
func DiscardInHerdr(task state.Task, c camp.Camp, client herdr.Client) error {
	if err := camp.Discard(c, task.ID); err != nil {
		return err
	}
	if task.HerdrTabID == "" {
		return nil
	}
	// Best-effort: an Interrupted task's tab is typically already gone
	// (that's usually why it's Interrupted in the first place) - a
	// failure here is nothing to act on, and must never block the
	// re-dispatch that called this.
	_ = client.TabClose(task.HerdrTabID)
	return nil
}

// scoutReportInstructions tells a scout soldier where to write its final
// report - the deliverable 'vx strike' gates on for a scout (see
// internal/report, internal/cli.runStrike). reportPath is already
// resolved from the soldier's own (possibly disambiguated) agent name, so
// the soldier never has to compute or guess it.
func scoutReportInstructions(reportPath string) string {
	return "\n\n---\n\nBefore you finish, write your final report as a single Markdown file at:\n\n  " +
		reportPath +
		"\n\nCreate any missing parent directories yourself. This report is your deliverable: " +
		"'" + cmdname.Name + " strike' will refuse to strike your camp without it."
}

// missionDeliverableInstructions tells a mission soldier what must exist when
// it ends its turn: commits on its camp branch (internal/settle treats a
// commit ahead of the camp's base as the mission's completion signal) and a
// closing "delivered:" line. Without a stated contract, a closing summary with
// an uncommitted tree reads like a legitimate end of the task, and the
// sentinel can only mark it unconfirmed. branch and base come from the
// task's camp; either may be empty for a task launched without one, in which
// case the text falls back to "your branch".
func missionDeliverableInstructions(branch, base string) string {
	where := "your branch"
	if branch != "" {
		where = "your branch (" + branch + ")"
	}
	ahead := ""
	if base != "" {
		ahead = ", ahead of " + base
	}
	return "\n\n---\n\nDeliverable: before you end your turn, your work must be committed on " + where + ahead +
		", and the last line of your final message must be \"delivered: <one-line summary of what you committed>\". " +
		"A turn that ends with uncommitted changes, or with only a summary, is not delivered: vexillum treats a mission as finished " +
		"only when a commit exists on its branch. If the task genuinely needs no code change, say so on that last line " +
		"(\"delivered: no change needed - <why>\") instead of leaving it out."
}

// pauseInstructions tells a soldier (mission or scout) to run long commands
// in the foreground and, for the one case that cannot be, how to declare that
// it is deliberately pausing its own turn. Without the declaration vexillum's
// sentinel cannot tell a deliberate wait apart from the turn simply being
// done: see internal/pause's package doc for why that ambiguity matters and
// why a file is what resolves it, never the turn's own prose.
//
// The text is the same for every harness (Claude Code, Pi, OpenCode): the
// foreground cap it names is stated per harness only as far as it is known
// (about 10 minutes in Claude Code), because a soldier on another harness
// would otherwise be told a number that is not its own.
func pauseInstructions(pausePath string) string {
	return "\n\n---\n\nNever pause on a background job: run long commands (test suites, benchmarks, builds) in the foreground and wait for them. " +
		"A foreground tool call is capped (about 10 minutes in Claude Code; the other harnesses set their own timeout). " +
		"If a command can take longer than that, split it into steps that each fit, or say so in your final message. " +
		"Do not background it and end your turn.\n\n" +
		"The pause file is only for a genuine external wait, something you cannot run in the foreground. " +
		"If you need to pause your own turn on purpose, write that BEFORE you end your turn as a file at:\n\n  " +
		pausePath +
		"\n\nFirst line: \"paused: <why>\". Optional second line: \"until: <when you expect it to resolve>\".\n" +
		"This is the only way vexillum knows you're deliberately waiting rather than finished - without it, " +
		"an idle turn with no finished deliverable is treated as unconfirmed, not successful. Only use this " +
		"for a real external wait, not an ordinary pause between steps.\n\n" +
		"When you wake from a pause, finish the original deliverable (the commit or the report above) before you end your turn. " +
		"Deleting the pause file is not finishing: a turn that ends right after the wait, with nothing delivered, is marked unconfirmed."
}

// needsDecisionInstructions tells a soldier (mission or scout) the one
// reliable way to ask the general a genuine blocking question in plain
// prose, instead of just ending its turn with a question a human happens
// to read later. herdr's own blocked-classifier - the only thing that
// can make vexillum's status machinery notice at all - reliably catches
// Claude Code's AskUserQuestion tool, but never a question left as
// ordinary prose (see the durable decision record's design report); this
// is vexillum's own convention for that other case, a
// "needs-decision:" status-line pattern (a structured,
// grep-able signal, never inferred from free-form language - see
// ExtractNeedsDecisionSignal, its consumer).
//
// A harness without a question selector of its own (Pi) is not told about
// one: the line is then its only way to ask.
func needsDecisionInstructions(harness Harness) string {
	when := "If you need a real decision or answer from the general before you can continue, and " +
		"you are not using the AskUserQuestion tool for it, end your turn with a line in exactly this " +
		"format (nothing else on that line):\n\n"
	if !harness.QuestionModal() {
		when = "If you need a real decision or answer from the general before you can continue, " +
			"end your turn with a line in exactly this format (nothing else on that line):\n\n"
	}
	if ext, ok := harness.(ExtensionHarness); ok {
		when = "If you need a real decision or answer from the general before you can continue, " +
			"call your " + ext.AskTool() + " tool with the question and the likely answers as options, and carry on " +
			"with the answer it returns. Only if that tool is not available in your session, end your turn " +
			"with a line in exactly this format (nothing else on that line):\n\n"
	}
	return "\n\n---\n\n" + when +
		"  needs-decision: " + needsDecisionPlaceholder + "\n\n" +
		"This is the only way vexillum can tell a genuine open question apart from your turn simply " +
		"ending - without it, ordinary prose ending in a question mark is never detected, and your task " +
		"is recorded as done, not blocked. Only use this for something you truly cannot proceed without; " +
		needsDecisionTrailer
}

// needsDecisionPlaceholder is the fill-in-the-blank text of the template
// line in needsDecisionInstructions. The pane echoes the whole dispatched
// prompt, template included, so ExtractNeedsDecisionSignal must never take
// this text for a question.
const needsDecisionPlaceholder = "<a one-line summary of the question and any options>"

// needsDecisionTrailer is the last sentence of needsDecisionInstructions,
// hence of every dispatched prompt: ExtractNeedsDecisionSignal only looks
// past its last occurrence in a transcript.
const needsDecisionTrailer = "do not use it for an ordinary status update."

// herdrAgentName builds a readable candidate name for the soldier's
// agent (and tab label): "vx-<slug of the task's prompt>". It's only a
// candidate: two prompts that produce the same slug can still collide if
// dispatched close together, which startAgent handles by falling back to
// a disambiguated name. Names must match herdr's
// [a-z][a-z0-9_-]{0,31} pattern.
func herdrAgentName(task state.Task) string {
	slug := slugify(task.Prompt, agentNameMaxLen-len(agentNamePrefix))
	if slug == "" {
		return agentNamePrefix + task.ID[:min(len(task.ID), agentNameMaxLen-len(agentNamePrefix))]
	}
	return agentNamePrefix + slug
}

// slugify lowercases s, collapses every run of non [a-z0-9] characters
// into a single "-", and trims to at most maxLen characters without
// cutting mid-word where avoidable.
func slugify(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}

	var b strings.Builder
	pendingDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			if pendingDash && b.Len() > 0 {
				b.WriteByte('-')
			}
			pendingDash = false
			b.WriteRune(r)
		default:
			pendingDash = true
		}
		if b.Len() >= maxLen {
			break
		}
	}

	out := b.String()
	if len(out) > maxLen {
		out = out[:maxLen]
	}
	return strings.Trim(out, "-")
}

// MapAgentStatus maps herdr's agent_status vocabulary (idle, working,
// blocked, done, unknown) to a Task status. Shared with internal/sentinel,
// which needs the exact same mapping when reconciling a live status
// against a task's persisted one.
func MapAgentStatus(status string) state.Status {
	switch status {
	case "working":
		// Only ever observed by a live poll (internal/sentinel) - a
		// settled agent prompt --wait result never returns this.
		return state.StatusRunning
	case "blocked":
		return state.StatusBlocked
	case "idle", "done":
		return state.StatusDone
	default:
		return state.StatusFailed
	}
}

// corroboratedStatus maps liveStatus the same way MapAgentStatus does,
// but never trusts an apparent Done on its own - idle only ever means the
// turn stopped responding, never why (internal/pause's package doc).
// Mirrors internal/sentinel's own settleIdleTask, via the shared
// internal/settle.HasCompletionSignal: a scout's report file or a
// mission's own commit ahead of its camp's base settles Done as before;
// otherwise a currently valid declared pause (internal/pause.Active)
// means the soldier is deliberately waiting on something of its own, not
// finished - StatusUnconfirmed, the same verdict the sentinel's own
// polling loop would reach for this task on its next tick, reached here
// instead so dispatch's own quick-settle can't race ahead of it and
// record a false Done first (the bug: a soldier with a valid pause file
// and no new commits used to be written Done straight out of dispatch,
// before the sentinel ever got a chance to check). A mapped
// Blocked/Running/Failed needs no corroboration and is returned
// untouched, so the common case (a real completion, or real ongoing
// work) stays exactly as fast as before this existed.
func corroboratedStatus(projectRoot string, task state.Task, liveStatus string) state.Status {
	mapped := MapAgentStatus(liveStatus)
	if mapped != state.StatusDone {
		return mapped
	}

	// A needs-decision: line (ExtractNeedsDecisionSignal) takes priority
	// over everything else an apparently-idle turn could mean: the
	// soldier explicitly said it's waiting on the general, which is the
	// most authoritative signal available - more so than a completion
	// signal or a declared pause, neither of which a soldier would also
	// have reason to leave behind mid-question.
	if _, found := FinalTurnNeedsDecision(task, task.Output); found {
		return state.StatusBlocked
	}

	// An idle turn whose pane still paints a turn in progress, or that
	// Claude Code says has background work still running, is not the
	// soldier's last: it is mid-tool-call, or it will write its final
	// report when the job completes. Leave the task Running for
	// internal/sentinel, which holds it until then, instead of saving a
	// transcript without that report as done.
	if _, notOver := settle.TurnNotOver(task.Output); notOver {
		return state.StatusRunning
	}

	if strong, _, err := settle.HasCompletionSignal(projectRoot, task); err == nil && strong {
		return state.StatusDone
	}

	if _, active, err := pause.Active(projectRoot, task.HerdrAgentName, time.Now()); err == nil && active {
		return state.StatusUnconfirmed
	}

	return state.StatusDone
}

func failHerdrTask(projectRoot string, task state.Task, cause error) (state.Task, error) {
	task.Status = state.StatusFailed
	task.Output = cause.Error()
	task.Failure = ExtractHarnessFailure(task.Harness, task.Model, cause, time.Now())
	task.UpdatedAt = time.Now().UTC()
	saved, err := updateTask(projectRoot, task.ID, func(current *state.Task) {
		current.Status = task.Status
		current.Output = task.Output
		current.Failure = task.Failure
		current.UpdatedAt = task.UpdatedAt
	})
	if err != nil {
		return task, fmt.Errorf("persisting failed state (after: %v): %w", cause, err)
	}
	return saved, cause
}

// startAgent starts the soldier's interactive session. A never-before-seen
// camp directory triggers Claude Code's one-time workspace trust dialog,
// which herdr surfaces as an "agent_not_ready" start failure rather than
// treating the agent as ready for prompts. Since a camp is always a
// worktree of a project the general already trusted enough to run
// `vx init` on, startAgent recognizes that specific dialog and
// dismisses it - but refuses to guess at any other kind of startup block.
//
// A just-created pane can also briefly report "agent_pane_busy" before
// its shell settles at an interactive prompt (observed in real use,
// undocumented); that's retried a few times before giving up, since
// there's no dialog to act on - just a race to wait out.
//
// If candidateName collides with another live agent (two prompts close
// enough to produce the same slug, observed dispatching soldiers in
// parallel), startAgent falls back once to a name disambiguated with a
// slice of taskID and returns whichever name actually ended up live -
// the caller needs that exact name for every later call.
func startAgent(client herdr.Client, harness Harness, candidateName, taskID, paneID string, extraArgs []string) (string, error) {
	err := startAgentWithBusyRetry(client, harness, candidateName, paneID, extraArgs)
	if herdr.IsNameTaken(err) {
		fallback := disambiguatedName(candidateName, taskID)
		fbErr := startAgentWithBusyRetry(client, harness, fallback, paneID, extraArgs)
		if fbErr != nil {
			return fallback, fmt.Errorf("starting soldier agent: %w", fbErr)
		}
		return fallback, nil
	}
	if err != nil {
		return candidateName, fmt.Errorf("starting soldier agent: %w", err)
	}
	return candidateName, nil
}

func startAgentWithBusyRetry(client herdr.Client, harness Harness, name, paneID string, extraArgs []string) error {
	err := startAgentOnce(client, harness, name, paneID, extraArgs)
	for attempt := 1; attempt < paneBusyMaxAttempts && herdr.IsPaneBusy(err); attempt++ {
		time.Sleep(paneBusyRetryDelay)
		err = startAgentOnce(client, harness, name, paneID, extraArgs)
	}
	return err
}

// promptWithStalledRetry retries a prompt submission that herdr reports
// as agent_prompt_stalled - a startup race right after a freshly started
// agent (see herdr.IsStalled), not a real failure, and safe to retry: a
// stalled attempt never actually reached the agent in the first place.
func promptWithStalledRetry(client herdr.Client, name, text string, timeoutMS int) (string, error) {
	status, err := client.AgentPrompt(name, text, probeStates, timeoutMS)
	for attempt := 1; attempt < promptStalledMaxAttempts && herdr.IsStalled(err); attempt++ {
		time.Sleep(promptStalledRetryDelay)
		status, err = client.AgentPrompt(name, text, probeStates, timeoutMS)
	}
	return probeResult(status, err)
}

func shortSuffix(taskID string) string {
	const n = 6
	if len(taskID) <= n {
		return taskID
	}
	return taskID[:n]
}

// disambiguatedName builds candidateName's collision fallback
// ("<candidate>-<suffix>"), truncating candidateName as needed so the
// result never exceeds herdr's agentNameMaxLen. A live case caught this:
// herdrAgentName already fills a slug out to exactly the 32-char limit
// for any long enough prompt, so appending "-<6-char-suffix>" without
// trimming produced a 39-char name herdr rejected outright
// (invalid_agent_name) - the fallback path failed even harder than the
// collision it was meant to recover from.
func disambiguatedName(candidateName, taskID string) string {
	suffix := shortSuffix(taskID)
	fallback := candidateName + "-" + suffix
	if len(fallback) <= agentNameMaxLen {
		return fallback
	}

	keep := agentNameMaxLen - 1 - len(suffix)
	if keep < 0 {
		keep = 0
	}
	if keep > len(candidateName) {
		keep = len(candidateName)
	}
	trimmed := strings.TrimRight(candidateName[:keep], "-")
	return trimmed + "-" + suffix
}

func startAgentOnce(client herdr.Client, harness Harness, name, paneID string, extraArgs []string) error {
	args := append(harness.HerdrExtraArgs(), extraArgs...)
	err := client.AgentStart(name, harness.HerdrAgentKind(), paneID, args...)
	if err == nil {
		return nil
	}
	if herdr.IsPaneBusy(err) {
		return err
	}
	if !herdr.IsNotReady(err) {
		if herdr.IsNotRunning(err) {
			now := time.Now()
			if f := ClassifyHarnessFailure(harness.HerdrAgentKind(), "", err.Error(), now); f != nil {
				return &HarnessFailureError{Failure: f, Cause: err}
			}
			return &HarnessFailureError{
				Failure: &state.TaskFailure{
					Class:      state.FailureStartupFailed,
					Summary:    truncateRunes(err.Error(), 180),
					Harness:    harness.HerdrAgentKind(),
					DetectedAt: now.UTC(),
				},
				Cause: err,
			}
		}
		return err
	}

	var recentOut, visibleOut string
	if out, readErr := client.AgentRead(name, 20); readErr == nil {
		recentOut = out
	}
	if vis, visErr := client.AgentReadVisible(name); visErr == nil {
		visibleOut = vis
	}

	dialog := harness.TrustDialog()
	if dialog.Marker != "" {
		if strings.Contains(strings.ToLower(recentOut), dialog.Marker) || strings.Contains(strings.ToLower(visibleOut), dialog.Marker) {
			if err := client.AgentSendKeys(name, dialog.Keys...); err != nil {
				return fmt.Errorf("dismissing workspace trust dialog: %w", err)
			}
			if waitUntilReady(client, name, trustDialogSettleWindow, trustDialogPollInterval) {
				return nil
			}
			return fmt.Errorf("soldier agent did not become ready after dismissing the workspace trust dialog")
		}
	}

	// Fail fast on interactive login, eligibility, or missing-provider walls
	// instead of polling through the full notReadyPollWindow.
	if wall := ClassifyStartupWall(harness.HerdrAgentKind(), "", visibleOut+"\n"+recentOut, time.Now()); wall != nil {
		return &HarnessFailureError{Failure: wall, Cause: err}
	}

	// Not a dialog vexillum knows how to answer. herdr gave up waiting, which
	// is not the same as the agent being stuck: ask it again for a while
	// before treating the start as a failure, and never type into the pane.
	if waitUntilReady(client, name, notReadyPollWindow, notReadyPollInterval) {
		return nil
	}
	return &HarnessFailureError{
		Failure: &state.TaskFailure{
			Class:      state.FailureStartupFailed,
			Summary:    truncateRunes(err.Error(), 180),
			Harness:    harness.HerdrAgentKind(),
			DetectedAt: time.Now().UTC(),
		},
		Cause: err,
	}
}

// waitUntilReady polls client.AgentReady for name until it reports ready or
// window passes. An agent herdr says does not exist (not_found) cannot come
// up, so the wait ends at once; any other error is a hiccup to poll through.
func waitUntilReady(client herdr.Client, name string, window, interval time.Duration) bool {
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		ready, err := client.AgentReady(name)
		if err == nil && ready {
			return true
		}
		if err != nil && herdr.IsNotFound(err) {
			return false
		}
		time.Sleep(interval)
	}
	return false
}
