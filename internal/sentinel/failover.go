package sentinel

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/isaias-alt/vexillum/internal/camp"
	"github.com/isaias-alt/vexillum/internal/health"
	"github.com/isaias-alt/vexillum/internal/herdr"
	"github.com/isaias-alt/vexillum/internal/pause"
	"github.com/isaias-alt/vexillum/internal/report"
	"github.com/isaias-alt/vexillum/internal/settle"
	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

// Injectable probes so unit tests verify sentinel failover without relying on
// host PATH or installed harness CLIs.
var (
	failoverLookPath      = exec.LookPath
	failoverDetectVersion = soldier.DetectHarnessVersion
)

// handleClassifiedFailure records the harness/model cooldown, attempts a
// deterministic zero-loss failover to the next healthy profile in
// task.FallbackChain, and falls back to settling StatusFailed with a wake when
// no safe failover is possible or the chain is exhausted.
//
// Returns (woke, err): woke is true when a wake was written (either because
// failover was not possible and the task settled StatusFailed, or because the
// relaunched fallback immediately settled out of Running).
func handleClassifiedFailure(
	projectRoot string,
	task state.Task,
	oldStatus state.Status,
	failure *state.TaskFailure,
	output, visible string,
	client herdr.Client,
) (bool, error) {
	now := time.Now().UTC()
	_ = health.RecordFailure(projectRoot, failure, now)

	if handled, woke, err := tryAutoFailover(projectRoot, task, failure, client, now); err != nil {
		return false, err
	} else if handled {
		return woke, nil
	}

	task.Status = state.StatusFailed
	task.Failure = failure
	task.Decision = nil
	task.IdleUnconfirmedSince = time.Time{}
	task.PauseSeenAt = time.Time{}
	task.UpdatedAt = now
	if strings.TrimSpace(output) != "" {
		task.Output = output
	} else if strings.TrimSpace(visible) != "" {
		task.Output = visible
	}
	saved, err := saveIfRunning(projectRoot, task)
	if err != nil {
		return false, fmt.Errorf("persisting failed task %s: %w", task.ID, err)
	}
	if !saved {
		return false, nil
	}
	if err := recordWake(projectRoot, task, oldStatus, state.StatusFailed, ""); err != nil {
		return false, fmt.Errorf("recording wake for failed task %s: %w", task.ID, err)
	}
	return true, nil
}

// tryAutoFailover walks task.FallbackChain deterministically when the camp is
// clean and has no completion signal yet, reusing the same camp worktree.
// handled is true when failover took ownership of the task (either relaunched
// and running, or settled on the new harness); false means the caller must
// settle the original failure normally.
func tryAutoFailover(
	projectRoot string,
	task state.Task,
	failure *state.TaskFailure,
	client herdr.Client,
	now time.Time,
) (handled bool, woke bool, err error) {
	if len(task.FallbackChain) == 0 || task.CampPath == "" || task.HerdrWorkspaceID == "" {
		return false, false, nil
	}
	// Never discard completed work (report or commits) or uncommitted edits.
	if strong, _, serr := settle.HasCompletionSignal(projectRoot, task); serr != nil || strong {
		return false, false, nil
	}
	if dirty, derr := camp.IsDirty(task.CampPath); derr != nil || dirty {
		return false, false, nil
	}

	// Pick the first healthy, available candidate in declared fallback order.
	chosenIdx, major, version := pickFallbackCandidate(projectRoot, task.FallbackChain, client, now)
	if chosenIdx < 0 {
		return false, false, nil
	}

	// Atomically claim the transition out of Running before closing the dead
	// tab or launching the replacement soldier.
	oldTab := task.HerdrTabID
	oldAgent := task.HerdrAgentName
	chosen := task.FallbackChain[chosenIdx]
	remaining := append([]state.FallbackCandidate(nil), task.FallbackChain[chosenIdx+1:]...)

	nextTask := prepareFailoverTask(task, failure, chosen, remaining, major, version, now)
	saved, err := saveIfRunning(projectRoot, nextTask)
	if err != nil {
		return false, false, fmt.Errorf("preparing failover for task %s: %w", task.ID, err)
	}
	if !saved {
		// Another command changed the task status concurrently.
		return true, false, nil
	}

	// Clean up the dead soldier's pane and any stale pause/report files.
	if oldTab != "" {
		_ = client.TabClose(oldTab)
	}
	if oldAgent != "" {
		_ = report.Remove(projectRoot, oldAgent, task.ID)
		_ = pause.Remove(projectRoot, oldAgent)
	}

	c := camp.Camp{
		Slot:   nextTask.CampSlot,
		Path:   nextTask.CampPath,
		Branch: nextTask.CampBranch,
		Base:   nextTask.CampBase,
	}

	// Loop through remaining candidates if the replacement itself immediately
	// fails with another classified unavailability error.
	cur := nextTask
	for {
		result, runErr := soldier.RunInHerdrAtRoot(projectRoot, cur.HerdrWorkspaceID, cur, c, client)
		if runErr == nil && result.Status == state.StatusRunning {
			return true, false, nil
		}
		if runErr == nil && result.Status != state.StatusFailed {
			// Immediately settled (e.g. done or blocked on the new harness).
			if werr := recordWake(projectRoot, result, state.StatusRunning, result.Status, ""); werr != nil {
				return true, false, fmt.Errorf("recording wake after failover for task %s: %w", task.ID, werr)
			}
			return true, true, nil
		}

		// Launch or fast-settle failed on this candidate.
		nextFailure := result.Failure
		if nextFailure == nil && runErr != nil {
			nextFailure = soldier.ExtractHarnessFailure(cur.Harness, cur.Model, runErr, time.Now().UTC())
		}
		if nextFailure != nil {
			_ = health.RecordFailure(projectRoot, nextFailure, time.Now().UTC())
		}

		if result.HerdrTabID != "" {
			_ = client.TabClose(result.HerdrTabID)
		}
		if result.HerdrAgentName != "" {
			_ = report.Remove(projectRoot, result.HerdrAgentName, cur.ID)
			_ = pause.Remove(projectRoot, result.HerdrAgentName)
		}

		idx, nextMajor, nextVer := pickFallbackCandidate(projectRoot, cur.FallbackChain, client, time.Now().UTC())
		if idx < 0 {
			// Chain exhausted: persist final failed state and emit wake.
			finalTask := result
			finalTask.Status = state.StatusFailed
			if finalTask.Failure == nil {
				finalTask.Failure = nextFailure
			}
			if finalTask.Output == "" && runErr != nil {
				finalTask.Output = runErr.Error()
			}
			finalTask.UpdatedAt = time.Now().UTC()
			if serr := state.Save(projectRoot, finalTask); serr != nil {
				return true, false, fmt.Errorf("persisting exhausted failover task %s: %w", cur.ID, serr)
			}
			if werr := recordWake(projectRoot, finalTask, state.StatusRunning, state.StatusFailed, ""); werr != nil {
				return true, false, fmt.Errorf("recording wake for exhausted failover task %s: %w", cur.ID, werr)
			}
			return true, true, nil
		}

		nextCand := cur.FallbackChain[idx]
		rem := append([]state.FallbackCandidate(nil), cur.FallbackChain[idx+1:]...)
		cur = prepareFailoverTask(cur, nextFailure, nextCand, rem, nextMajor, nextVer, time.Now().UTC())
		if serr := state.Save(projectRoot, cur); serr != nil {
			return true, false, fmt.Errorf("persisting chained failover task %s: %w", cur.ID, serr)
		}
	}
}

func pickFallbackCandidate(projectRoot string, chain []state.FallbackCandidate, client herdr.Client, now time.Time) (idx int, major int, version string) {
	onHC := herdr.RecordedBackend(client) == herdr.BackendHC
	for i, cand := range chain {
		h := cand.Harness
		if h == "" {
			h = soldier.HarnessClaude
		}
		bin, err := soldier.HarnessBinary(h)
		if err != nil {
			continue
		}
		if _, err := failoverLookPath(bin); err != nil {
			continue
		}
		m, v, err := failoverDetectVersion(h)
		if err != nil {
			continue
		}
		if onHC && h == soldier.HarnessOpenCode && m != 2 {
			continue
		}
		if _, cooling, err := health.ActiveCooldown(projectRoot, h, cand.Model, now); err == nil && cooling {
			continue
		}
		return i, m, v
	}
	return -1, 0, ""
}

func prepareFailoverTask(
	prev state.Task,
	failure *state.TaskFailure,
	chosen state.FallbackCandidate,
	remaining []state.FallbackCandidate,
	major int,
	version string,
	now time.Time,
) state.Task {
	next := prev
	attempt := state.FailoverAttempt{
		Profile:  prev.Profile,
		Harness:  prev.Harness,
		Model:    prev.Model,
		Effort:   prev.Effort,
		FailedAt: now,
	}
	if failure != nil {
		attempt.Class = failure.Class
		attempt.Summary = failure.Summary
	}
	next.FailoverAttempts = append(append([]state.FailoverAttempt(nil), prev.FailoverAttempts...), attempt)
	next.FallbackChain = remaining

	h := chosen.Harness
	if h == "" {
		h = soldier.HarnessClaude
	}
	next.Profile = chosen.Profile
	next.Harness = h
	next.Model = chosen.Model
	next.Effort = chosen.Effort
	next.HarnessMajor = major
	next.HarnessVersion = version
	next.HarnessSession = ""

	next.Status = state.StatusPending
	next.Failure = nil
	next.Decision = nil
	next.Output = ""
	next.HerdrTabID = ""
	next.HerdrPaneID = ""
	next.HerdrAgentName = ""
	next.IdleUnconfirmedSince = time.Time{}
	next.AgentNotFoundSince = time.Time{}
	next.PauseSeenAt = time.Time{}
	next.PromptSubmittedAt = time.Time{}
	next.UpdatedAt = now
	return next
}
