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
// Note on rate_limited: all four harnesses (Claude Code, OpenCode, Pi, agy)
// already run in-process retry/backoff loops for transient 429s before ending
// the turn, so a turn that terminates and reaches sentinel with rate_limited
// has already exhausted the harness's own retry budget.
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

// isCampSafeForFailover enforces zero-loss failover by failing closed on every
// check: a scout with an existing report, a mission with new commits (or no
// recorded CampBase, or a git error), or any camp with uncommitted/untracked
// edits (or an unreadable git status) is never auto-replaced.
func isCampSafeForFailover(projectRoot string, task state.Task) bool {
	if task.CampPath == "" {
		return false
	}
	switch task.Kind {
	case state.KindScout:
		if task.HerdrAgentName != "" && report.Exists(projectRoot, task.HerdrAgentName, task.ID) {
			return false
		}
	case state.KindMission:
		if task.CampBase == "" {
			return false
		}
		has, err := camp.HasNewCommits(task.CampPath, task.CampBase)
		if err != nil || has {
			return false
		}
	}
	dirty, err := camp.IsDirty(task.CampPath)
	if err != nil || dirty {
		return false
	}
	return true
}

// tryAutoFailover walks task.FallbackChain deterministically when the camp is
// leased, clean, and has no deliverable yet, reusing the same camp worktree.
// All state transitions run under tasks/.lock via state.Update/saveIfRunning
// so a concurrent vx strike or vx redispatch is never overwritten.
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
	leased, err := camp.LeasedTasks(projectRoot)
	if err != nil || !leased[task.ID] {
		return false, false, nil
	}
	if !isCampSafeForFailover(projectRoot, task) {
		return false, false, nil
	}

	chosenIdx, major, version := pickFallbackCandidate(projectRoot, task.FallbackChain, client, now)
	if chosenIdx < 0 {
		return false, false, nil
	}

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
		return true, false, nil
	}

	if oldTab != "" {
		_ = client.TabClose(oldTab)
	}
	if oldAgent != "" {
		_ = pause.Remove(projectRoot, oldAgent)
	}

	c := camp.Camp{
		Slot:   nextTask.CampSlot,
		Path:   nextTask.CampPath,
		Branch: nextTask.CampBranch,
		Base:   nextTask.CampBase,
	}

	cur := nextTask
	for {
		result, runErr := soldier.RunInHerdrAtRoot(projectRoot, cur.HerdrWorkspaceID, cur, c, client)
		if runErr == nil && result.Status == state.StatusRunning {
			return true, false, nil
		}
		if runErr == nil && result.Status != state.StatusFailed {
			if werr := recordWake(projectRoot, result, state.StatusRunning, result.Status, ""); werr != nil {
				return true, false, fmt.Errorf("recording wake after failover for task %s: %w", task.ID, werr)
			}
			return true, true, nil
		}

		nextFailure := result.Failure
		if nextFailure == nil && runErr != nil {
			nextFailure = soldier.ExtractHarnessFailure(cur.Harness, cur.Model, runErr, time.Now())
		}
		if nextFailure != nil {
			_ = health.RecordFailure(projectRoot, nextFailure, time.Now().UTC())
		}

		// Only advance to another fallback hop when the failure is a classified
		// harness unavailability error and the camp is still clean/uncommitted.
		canAdvance := nextFailure != nil && isCampSafeForFailover(projectRoot, result)
		idx, nextMajor, nextVer := -1, 0, ""
		if canAdvance {
			idx, nextMajor, nextVer = pickFallbackCandidate(projectRoot, cur.FallbackChain, client, time.Now().UTC())
		}

		if idx < 0 {
			// Chain exhausted, unclassified failure, or camp became dirty:
			// persist final failed state under lock only if still ours.
			var finalTask state.Task
			updated, uerr := state.Update(projectRoot, cur.ID, func(onDisk *state.Task) (bool, error) {
				if onDisk.Redispatches != cur.Redispatches || (onDisk.Status != state.StatusFailed && onDisk.Status != state.StatusPending) {
					return false, nil
				}
				onDisk.Status = state.StatusFailed
				if onDisk.Failure == nil {
					onDisk.Failure = nextFailure
				}
				if onDisk.Output == "" && runErr != nil {
					onDisk.Output = runErr.Error()
				}
				onDisk.UpdatedAt = time.Now().UTC()
				finalTask = *onDisk
				return true, nil
			})
			if uerr != nil {
				return true, false, fmt.Errorf("persisting exhausted failover task %s: %w", cur.ID, uerr)
			}
			if !updated {
				return true, false, nil
			}
			if werr := recordWake(projectRoot, finalTask, state.StatusRunning, state.StatusFailed, ""); werr != nil {
				return true, false, fmt.Errorf("recording wake for exhausted failover task %s: %w", cur.ID, werr)
			}
			return true, true, nil
		}

		// Claim the next hop atomically under lock, verifying the task was not
		// struck or redispatched and the camp is still leased to it.
		nextCand := cur.FallbackChain[idx]
		rem := append([]state.FallbackCandidate(nil), cur.FallbackChain[idx+1:]...)
		nextAttempt := prepareFailoverTask(cur, nextFailure, nextCand, rem, nextMajor, nextVer, time.Now().UTC())
		hopSaved, uerr := state.Update(projectRoot, cur.ID, func(onDisk *state.Task) (bool, error) {
			if onDisk.Redispatches != cur.Redispatches || (onDisk.Status != state.StatusFailed && onDisk.Status != state.StatusPending) {
				return false, nil
			}
			leasedNow, lerr := camp.LeasedTasks(projectRoot)
			if lerr != nil || !leasedNow[cur.ID] {
				return false, nil
			}
			*onDisk = nextAttempt
			return true, nil
		})
		if uerr != nil {
			return true, false, fmt.Errorf("persisting chained failover task %s: %w", cur.ID, uerr)
		}
		if !hopSaved {
			return true, false, nil
		}

		if result.HerdrTabID != "" {
			_ = client.TabClose(result.HerdrTabID)
		}
		if result.HerdrAgentName != "" {
			_ = pause.Remove(projectRoot, result.HerdrAgentName)
		}
		cur = nextAttempt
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
