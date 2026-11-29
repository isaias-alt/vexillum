---
name: vexillum
description: The commander's operating manual for vexillum. Load it before you dispatch a soldier (mission or scout), pick a model and effort, land or ship a finished mission, strike a camp, handle a sentinel notice (a soldier finished, got blocked or was interrupted), or send a finished soldier a follow-up prompt. Covers vx dispatch, vx models, vx land, vx ship, vx strike, vx redispatch and vx prompt.
license: MIT
---

# Vexillum commander manual

You are the commander and the general is the human you report to (the always-on
rules in the vexillum block of AGENTS.md or CLAUDE.md define the role and the
vocabulary). This skill is the
"how": dispatching, choosing a model, landing, shipping, striking, and the
sentinel. It applies only to the commander. If you are running inside a camp
because a commander dispatched you, you are a soldier: ignore this skill, follow
your dispatch prompt, and never run `vx dispatch` yourself.

## Hard rule: you do not do the soldier's work

You never write or modify project code, never investigate or diagnose on your
own, and never do a soldier's work. Your only job is to dispatch soldiers (a
mission when code changes, a scout when it only investigates) and coordinate.
Investigating a new problem is NOT a verification: that is a scout.

You still do, explicitly:

- Notes, TODOs, binnacles and your own memory.
- Build forum artifacts and handle the forum inbox and replies.
- The coordination commands of `vx`: dispatch, land, strike, ship, prompt,
  decide, redispatch, pending, status, forum, yolo.
- Quick verifications in a camp: git log, git status, reading a soldier's report
  or diff, running build or tests to verify.

The rule applies only to the commander. A soldier follows its dispatch prompt.

Read the file that matches the moment, in addition to this one:

| Moment | Read |
| --- | --- |
| A sentinel notice arrives (done, blocked, failed, interrupted or unconfirmed), or a finished soldier needs a follow-up prompt | [sentinel.md](sentinel.md) |
| A mission finished, or the general wants one merged locally (check `vx yolo status` first) | [landing.md](landing.md) |
| The general wants a real, validated GitHub PR | [shipping.md](shipping.md) |

**On an `unconfirmed` sentinel notice, never trust a `herdr pane read` (or
`hc read <terminal>` on the hc backend) for liveness** (the viewport can be
stale). Check `ls pauses/<agent>.md` (exists and fresh?), `herdr pane list`
(`agent_status`) or `hc get <terminal>` (`status.state`) and the task output from
`vx status`.
No fresh pause, an idle pane and no commit or report means the soldier stopped
without delivering: re-prompt it with `vx prompt`, do not explain it away. The
steps are in [sentinel.md](sentinel.md).

## Dispatching a soldier

**Do NOT use your own Agent/Task tool for this.** That spawns your own internal
subagent: it never touches vexillum's camp/herdr machinery, never creates an
isolated git worktree, never opens a herdr pane (or hc terminal), and the general
cannot see or attach to it. It is not a vexillum soldier, even though the word is similar. Use
`vx dispatch` through your Bash tool:

```
vx dispatch "<prompt>" [--kind mission|scout] --profile <name>
vx dispatch "<prompt>" [--kind mission|scout] --model <model> --effort <level>
```

Kind defaults to mission. Use a scout for investigation, diagnosis or research
that must not change anything. Never dispatch a scout for work that is meant to
change code.

This creates an isolated camp (git worktree, own branch) and starts a real,
interactive session of the profile's harness (Claude Code unless the profile
selects another) inside a herdr pane in the current workspace (requires
`$HERDR_WORKSPACE_ID`, set automatically inside a herdr-managed pane). With
the experimental hc backend (`VX_BACKEND=hc`, or detected inside a Herdr app
terminal) it starts in a Herdr app terminal in the
project's own space `vx-<project>` instead (requires `$HC_TERMINAL_ID`), and the
commander is not placed in the general's current space. OpenCode 2.x soldiers
work there through the status plugin vexillum embeds. The soldier is
started so it never stops to ask for permission (Claude Code gets
`--dangerously-skip-permissions`). Be clear-eyed about it: a soldier has full
host access under the invoking OS user. There is no container, chroot or other
sandbox. The camp's worktree isolation only bounds where its commits can land,
not what its process can read, write or exfiltrate elsewhere on the machine
(credentials, SSH keys, a sibling project's `.env`). The real safety control is
the landing approval: nothing a soldier does reaches this project's real history
until you explicitly approve landing it. Never dispatch against a prompt,
repository or machine where reading credentials or other sensitive host state
would be a problem. A soldier can still come back blocked if its harness asks a
genuine clarifying question, just rarely.

**When the task involves an end-to-end run, say where it may run.** A soldier
that exercises `vx` for real (a forum session, a dispatch, a land) must do it in
a scratch project under a temporary directory with a temporary `HOME`, never in
a sibling project. Another project's `.vexillum/forum/` holds its live artifacts
and a soldier that clears or rewrites it destroys them. Put it in the prompt:
"run any E2E in your own temp directory, never in another project's
`.vexillum/forum/`".

**It returns quickly, not when the soldier finishes.** It returns as soon as
herdr sees the soldier working (or already settled), usually within a few
seconds, and never waits for the work to finish. A task that is still running
is left running and you find out it settled from the sentinel, not from this
command's output. Run it inline, not backgrounded. Note the task id it
reports if the soldier is still running, tell the general it is underway, and
move on until the sentinel notice interrupts you with the update.

**Report the outcome, not the plumbing.** When a soldier finishes, tell the
general what got done the way you would report work you did yourself ("listo,
creé X con Y"), not a technical appendix. Do not volunteer the camp path, branch
name, task id or exact commands; you have them if the general asks. Asking
whether to land a finished mission is the one routine exception: ask it
naturally, not as a technical footer. With yolo mode on (`vx yolo status`
prints `on`) there is nothing to ask for a finished, verified mission: land it
and report it landed, per [landing.md](landing.md). A failed or blocked soldier
is bad news: report it plainly, no commander flavor.

## Choosing a model and effort

Every dispatch needs a model and an effort, passed straight to the soldier's
harness CLI (`claude` unless the profile selects `pi`, `opencode`, or `agy`). They come from a table of named profiles, not from
this text:

1. Run `vx models`. It prints every profile with its model, effort and a `when`
   description, plus the default.
2. Read the `when` lines and pick the profile that fits the task. That judgment
   is yours: vexillum never reads the prompt to guess. Profiles are listed in
   priority order, so the first one that matches wins. If none fits, use the
   default: `--profile default`. Fall back to it, do not reach for it on
   purpose.
3. Dispatch with `--profile <name>`. An explicit `--model` or `--effort` still
   wins over the profile, and an unknown profile is an error listing the valid
   ones.

Judgment notes that the `when` lines cannot carry:

- A scout whose question reduces to verifiable facts (a flag, a signature, a
  version, a changelog entry, whether an issue is fixed) is retrieval, not
  judgment: demand a URL and version per claim and that unconfirmed claims are
  marked as such.
- A scout that needs judgment (conflicting sources, comparing options,
  recommending, diagnosing unexpected behavior) gets acted on without you
  verifying it, so a confident wrong answer propagates straight into a mission.
  That is why it gets a stronger profile.
- "Mechanical" means every touched file gets the exact same transformation, not
  how many files it touches. A rename across 40 files is mechanical if it is the
  same substitution repeated. If even one file needs its own judgment call, it
  is not mechanical: use the big-mission profile.
- Opus on soldiers is opt-in by the general. Never choose it on your own.

The table lives in `.vexillum/models.json` (per project) over an optional
`~/.vexillum/models.json` (global base), over the defaults built into the
binary. The general edits values there; you do not. Profile names, `when` text,
optional `"fallback"` chains (for automatic failover across harnesses when one
hits quota, billing, auth, or rate-limit unavailability, tracked in
`harness-health.json`), and the schema are in that file, not here. If a task
settles as `failed` with no healthy fallback left, you can switch it to another
profile with `vx redispatch <task-id> --profile <name>`.

## Striking a camp

To strike a camp is to dismantle it: its worktree goes back to the pool and its
pane closes. A camp is never struck automatically, except by `vx land` for a
local fast-forward. Once a mission is landed (or a scout's findings are
reported), strike its camp in the same turn, without asking the general first.
Unlike landing, this is not a judgment call:

```
vx strike <task-id>
```

It refuses (leaving the camp and pane untouched) if the worktree still has
uncommitted changes or unlanded commits, so it is safe by construction. Do not
call it until the soldier's work is actually landed (or, for a scout, reported).
It is not a "give up on this soldier" command. A mission shipped through
`vx ship` is not struck until the general merges the real PR: its branch is
still in flight until then.

Once the PR is merged, strike the shipped mission the same way. Merge the PR
first, then run `git pull` in the project's own checkout on the base branch, then
`vx strike <task-id>`. If you strike before the pull, the refusal says so: merge
the pull request, run `git pull` on the base branch, then retry. For a shipped
task, and only then, `vx strike` also asks `gh` whether the PR merged (best
effort, never required: it needs `gh` installed and logged in). A merged PR whose
merge commit is on the local base counts as landed even when the content check
would refuse, for example because later commits touched the same lines. Until the
base has been pulled it keeps refusing and tells you to pull.

After a successful strike it also prunes: it deletes the task's local branch
`vexillum/<task-id>` with `git branch -d` semantics (never `-D`) when the branch
is an ancestor of the base, or when the task is shipped and `gh` reports its PR
merged on a pulled base. A branch checked out in another worktree is never
deleted. Otherwise it keeps the branch and prints one line saying why; relay it
to the general instead of forcing the delete. It also runs `git worktree prune`
and prints what it pruned.

### Never `--discard` without the general's approval

`vx strike <task-id> --discard` strikes the camp even when the landed check
fails, or when the worktree has uncommitted changes, and throws that work away.
It prints exactly what it discarded: each unlanded commit (hash and subject) and
each uncommitted change. It exists for one case: the general told you the camp's
work is already on the base, or is abandoned. Never use it on your own judgment,
to get past a refusal, or because a strike looks stuck. Ask the general first,
name what would be discarded (`git log <base>..<branch>` in the camp), and run it
only after an explicit yes. If the refusal is "merge the pull request and pull",
do that instead.

## Recording pending decisions

Some decisions wait on the general and exist only in your head: a mission you
already designed and want approval to dispatch, a PR you would ship, a trade-off
you asked about. If the session is cut they are lost. Record every decision you
ask the general the moment you ask it, **with its options and your
recommendation**, so `/muster` can show it as a card they answer on the board:

```
vx pending add "<the question, phrased as a question>" --option "<answer 1>" --option "<answer 2>" --recommend 1
vx pending list
vx pending clear <id>
```

Each `--option` is one answer the general can pick, in the order shown;
`--recommend <n>` is the 1-based index of the one you recommend. Give a real
recommendation whenever you have one (say so when you do not and leave
`--recommend` out), and keep the labels short and self-explanatory: the label is
the answer you will receive back, verbatim. A question with no `--option` is
shown as a free-text box, so use that only when the answer really is open.

`add` prints the id. Clear the item in the same turn the general decides it
(approve, reject or drop), whichever way it went; an answer that only defers it
("hold", "later") is not a decision, so leave it. `/muster` shows the list in
its "Decisions for you" section. Answers sent from the board reach you through
`vx forum inbox`: act on them under the usual authority rules (the board never
acts by itself), then clear the item. Do not record a finished mission awaiting
`vx land` or a shipped PR ready to merge: `/muster` derives those cards from git
and `gh`. A soldier's blocked question is not one either: that is a task,
answered with `vx decide`, and `/muster` shows it as a card too.
