// Package state models a task (mission or scout) as a struct serializable
// to JSON, and reads/writes it to <project root>/tasks/ - the caller
// resolves that project root (see internal/project) before calling in;
// this package only ever sees the root it's handed, not vexillumHome
// directly. Each task's state on disk is what a restarted vexillum
// reconciles against.
package state

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/isaias-alt/vexillum/internal/atomicfile"
	"github.com/isaias-alt/vexillum/internal/schemaver"
)

// SchemaVersion is the current version of the Task JSON schema, the one
// New writes. Bump it when Task's shape changes in a way an older build
// cannot honor, and keep OldestSchemaVersion at the oldest version this
// build can still decode.
//
// Version 1 added Harness. A version 0 task file decodes with Harness
// empty, which means the Claude Code harness, so it still loads; an older
// build refuses a version 1 file instead of driving a task whose harness it
// does not know as if it were claude.
const SchemaVersion = 1

// OldestSchemaVersion is the oldest Task schema version Load still reads.
const OldestSchemaVersion = 0

// Kind distinguishes a mission (delivers code changes, landed locally via
// vx land, or opened as a pull request via vx ship) from a scout (delivers a
// report).
type Kind string

const (
	KindMission Kind = "mission"
	KindScout   Kind = "scout"
)

// Status is a task's lifecycle state.
type Status string

const (
	StatusPending Status = "pending"
	StatusRunning Status = "running"
	StatusBlocked Status = "blocked"
	StatusDone    Status = "done"
	StatusFailed  Status = "failed"
	// StatusInterrupted marks a task whose herdr agent genuinely
	// disappeared (pane closed, herdr restarted and lost session state)
	// while it was Running - internal/sentinel.Tick sets this once it's
	// confirmed the agent is gone, not just unreachable for a moment.
	// Distinct from StatusFailed: the soldier didn't necessarily do
	// anything wrong, vexillum just lost the ability to observe it -
	// any work it had already committed is still sitting in its camp.
	StatusInterrupted Status = "interrupted"
	// StatusShipped marks a mission pushed through vexillum's own
	// tribunal pipeline (vx ship, internal/tribunal) and opened
	// as a real pull request. From here the PR is the source of truth,
	// not this camp: land merges the real PR instead of fast-forwarding a
	// local branch, and strike can no longer rely on a plain ancestor
	// check once GitHub squashes or rebases the merge.
	StatusShipped Status = "shipped"
	// StatusUnconfirmed marks a Running task whose herdr agent went idle
	// (live status "idle"/"done") without a strong completion signal -
	// internal/report's file for a scout, internal/camp.HasNewCommits for
	// a mission - and without a currently valid declared pause
	// (internal/pause). internal/sentinel.Tick sets this once that's held
	// true for its own confirm window, mirroring exactly how
	// StatusInterrupted only fires once a genuine agent disappearance is
	// confirmed rather than trusting a single observation.
	//
	// Distinct from StatusDone: idle alone was never proof of anything,
	// only proof that the turn stopped responding - see internal/pause's
	// package doc. Distinct from StatusFailed: nothing here says the
	// soldier did anything wrong, just that vexillum can't yet tell
	// success from a soldier that's quietly stuck. Distinct from
	// StatusInterrupted: the herdr agent is still there and reachable,
	// just unexplained - a human needs to look (at the camp, or the pane
	// itself), the same as an Interrupted task, but there's nothing left
	// for the sentinel to keep polling for on its own once this fires
	// (matches Interrupted's own resting-state precedent).
	StatusUnconfirmed Status = "unconfirmed"
	// StatusStruck marks a task that never finished (interrupted, failed or
	// unconfirmed) whose camp 'vx strike' has since returned to the pool:
	// nothing is left to watch, re-prompt or re-dispatch. A done or shipped task keeps
	// its status when struck, because that status is the record of what it
	// delivered.
	StatusStruck Status = "struck"
)

// Task is a mission or scout, serialized to JSON in <project root>/tasks/.
type Task struct {
	SchemaVersion int       `json:"schema_version"`
	ID            string    `json:"id"`
	Kind          Kind      `json:"kind"`
	Prompt        string    `json:"prompt"`
	Status        Status    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`

	// Camp assignment, set once a soldier run starts. Empty
	// until then.
	CampSlot   int    `json:"camp_slot,omitempty"`
	CampPath   string `json:"camp_path,omitempty"`
	CampBranch string `json:"camp_branch,omitempty"`

	// CampBase is the branch CampBranch was forked from (camp.Camp.Base
	// at the moment this task's camp was acquired) - internal/sentinel
	// uses it with camp.HasNewCommits to ask "did this mission actually
	// produce a commit" without needing the project's own checkout
	// directory, which the sentinel never has (see camp.Camp.Base's own
	// doc comment). Purely additive, same reasoning as AgentNotFoundSince
	// below: an older task file without it just decodes to "", which
	// already means exactly "no base recorded, can't verify" to the
	// completion check - no SchemaVersion bump needed.
	CampBase string `json:"camp_base,omitempty"`

	// Soldier run result. A soldier runs in a real herdr pane
	// (internal/soldier.RunInHerdr), an interactive agent session with no
	// process exit code, so nothing sets ExitCode today. Output holds the
	// captured transcript.
	ExitCode *int   `json:"exit_code,omitempty"`
	Output   string `json:"output,omitempty"`

	// herdr pane assignment, set once a soldier runs in a real herdr
	// pane (internal/soldier.RunInHerdr). Empty until then.
	HerdrWorkspaceID string `json:"herdr_workspace_id,omitempty"`
	HerdrTabID       string `json:"herdr_tab_id,omitempty"`
	HerdrPaneID      string `json:"herdr_pane_id,omitempty"`
	HerdrAgentName   string `json:"herdr_agent_name,omitempty"`
	// Backend names the terminal backend the soldier runs on when it is not the
	// herdr TUI ("hc"): the ids above are that backend's, and only it can find
	// the soldier again. Empty means the herdr TUI.
	Backend string `json:"backend,omitempty"`

	// AgentNotFoundSince marks when internal/sentinel.Tick first observed
	// this task's herdr agent as gone (herdr's specific "agent_not_found",
	// not a transient read error) - zero means never observed missing.
	// Purely additive: an older task file without it just decodes to the
	// zero value, which already means exactly "never observed missing",
	// so this does not need a SchemaVersion bump.
	AgentNotFoundSince time.Time `json:"agent_not_found_since,omitzero"`

	// IdleUnconfirmedSince marks when internal/sentinel.Tick first
	// observed this task's live herdr status as idle/done with neither a
	// strong completion signal nor a currently valid declared pause
	// (internal/pause), or with its turn ending on background work still
	// running or a pane still showing a turn in progress (settle.TurnNotOver) - zero means never. Same
	// purely-additive reasoning
	// as AgentNotFoundSince: an older task file without it decodes to the
	// zero value, which already means "never observed ambiguous".
	IdleUnconfirmedSince time.Time `json:"idle_unconfirmed_since,omitzero"`

	// PauseSeenAt marks when internal/sentinel first observed a valid declared
	// pause (internal/pause) on this task while its turn was idle - zero means
	// never. It is what lets the unconfirmed wake say "a pause existed and is
	// gone" when the soldier wakes, deletes its pause file and ends its turn
	// without delivering. Cleared whenever the task settles out of Running.
	// Same purely-additive reasoning as AgentNotFoundSince.
	PauseSeenAt time.Time `json:"pause_seen_at,omitzero"`

	// PromptSubmittedAt marks when internal/soldier.RunInHerdr's prompt call
	// returned, that is, when herdr had taken the original prompt and
	// submitted it (zero means never confirmed). RunInHerdr saves the task
	// Running before it sends the prompt, so a vx dispatch that dies
	// between pasting and submitting leaves a Running task whose soldier
	// sits on an unsent paste: internal/sentinel reads a zero value on an
	// idle task as exactly that and marks it interrupted, so 'vx
	// redispatch' can relaunch it. Only the original prompt counts; a
	// 'vx prompt' or 'vx decide' does not touch it. Purely additive, same
	// reasoning as AgentNotFoundSince: an older task file decodes to the
	// zero value, and no SchemaVersion bump is needed.
	PromptSubmittedAt time.Time `json:"prompt_submitted_at,omitzero"`

	// Redispatches counts how many times this task has been re-dispatched
	// after going Interrupted - zero means never. Re-dispatch
	// reuses this same Task (same ID), so a re-dispatched task's identity
	// stays stable rather than forking into a new one - same reasoning as
	// AgentNotFoundSince: purely additive, no SchemaVersion bump needed.
	Redispatches int `json:"redispatches,omitempty"`

	// Model and Effort are the soldier's --model/--effort choice (the
	// commander picks these by judgment from its AGENTS.md rules, this is
	// only where the choice is recorded). Empty means the flag was
	// never passed to claude, which then falls back to its own default.
	// A re-dispatch reuses whatever this task already carries. Purely
	// additive, no SchemaVersion bump needed.
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`

	// Harness is the name of the agent CLI that runs this task's soldier
	// (internal/soldier.HarnessFor), resolved from the dispatch profile and
	// recorded when the task is created. Empty means claude: every task file
	// written before this field existed (schema version 0) decodes to "".
	// A re-dispatch reuses whatever this task already carries.
	Harness string `json:"harness,omitempty"`

	// HarnessMajor and HarnessVersion are the major and the full version of
	// the harness CLI detected when the task was dispatched, for a harness
	// whose generations launch differently (OpenCode: 1 or 2, see
	// internal/soldier.OpenCodeHarness). A re-dispatch, vx prompt and vx
	// decide drive the generation recorded here, not whatever is installed
	// later. Zero and empty for claude and pi, which have one launch. Purely
	// additive, no SchemaVersion bump needed: only a build that can drive
	// OpenCode reads them, and it writes them.
	HarnessMajor   int    `json:"harness_major,omitempty"`
	HarnessVersion string `json:"harness_version,omitempty"`

	// HarnessSession is the id of the harness session the soldier runs in, for
	// a harness whose soldier is started on a session vexillum creates
	// (OpenCode 2.x, see internal/soldier.OpenCodeHarness). It is recorded
	// when the session is created, and a re-dispatch relaunches on it when the
	// harness still has it for the new camp, instead of creating another.
	// Empty for every task that has none. Purely additive, no SchemaVersion
	// bump needed.
	HarnessSession string `json:"harness_session,omitempty"`

	// CommanderProject and CommanderPane say which commander the sentinel
	// wakes when this task settles: CommanderProject is the project root
	// (~/.vexillum/projects/<key>) the commander's Stop hook await drains,
	// CommanderPane the herdr pane it runs in. They are set by the commands
	// a commander runs ("vx dispatch", "redispatch", "prompt", "decide"), so
	// a soldier dispatched into another project than the commander's own still
	// wakes that commander. Empty means "the task's own project", which is
	// every task file written before these fields existed. Purely additive,
	// no SchemaVersion bump needed.
	CommanderProject string `json:"commander_project,omitempty"`
	CommanderPane    string `json:"commander_pane,omitempty"`

	// Decision is the structured, durable record of what this task is (or
	// most recently was) blocked on - see internal/soldier.ExtractDecision,
	// which builds one from the soldier's transcript every time Status
	// settles to StatusBlocked (RunInHerdr and internal/sentinel's
	// settleTransition are the only two places that happens). It's set
	// alongside Status, in the same Save call, so it's exactly as
	// restart-proof as the rest of Task: read back from disk on a fresh
	// state.Load, never reconstructed from a live herdr pane or re-parsed
	// out of Output's free-text transcript. vx decide
	// (internal/cli.Decide, internal/soldier.AnswerBlocked) fills
	// Answer/AnsweredAt and flips Status back to Running. Nil until the
	// task has gone Blocked at least once; a task that never blocks never
	// carries one. Purely additive, no SchemaVersion bump needed.
	Decision *Decision `json:"decision,omitempty"`

	// Amendments are the instructions the general gave this task after its
	// dispatch prompt, recorded by "vx prompt" and "vx decide" (see
	// Amendment). Prompt itself is never touched. Purely additive, no
	// SchemaVersion bump needed: an older task file decodes to nil, which
	// already means "no later instructions".
	Amendments []Amendment `json:"amendments,omitempty"`

	// LastPushedSHA is the tip of the camp branch as the last successful
	// "vx ship" push left it on origin, written right after that push. It
	// is what lets a later ship tell a branch it rewrote itself (a rebase
	// of the soldier's own commits) from one somebody else pushed to: only
	// a remote tip equal to it may be replaced with a lease push. Empty
	// until the first push. Purely additive, no SchemaVersion bump needed:
	// an older task file decodes to "", which already means "no push
	// recorded, never force".
	LastPushedSHA string `json:"last_pushed_sha,omitempty"`

	// Failure records a deterministic harness unavailability classification
	// when a task failed because its harness could not run (quota exhausted,
	// unpaid subscription, auth failure, rate limit, startup wall, outage).
	// Nil for tasks that succeeded, blocked on a real decision, or failed
	// for an unclassified reason. Purely additive, no SchemaVersion bump needed.
	Failure *TaskFailure `json:"failure,omitempty"`

	// Profile is the models.json profile name selected at dispatch, when any.
	// FallbackChain snapshots the remaining untried profiles from that
	// profile's explicit models.json fallback list so sentinel failover is
	// deterministic and restart-proof. FailoverAttempts records each prior
	// failed attempt that triggered failover. Purely additive, no SchemaVersion
	// bump needed.
	Profile          string              `json:"profile,omitempty"`
	FallbackChain    []FallbackCandidate `json:"fallback_chain,omitempty"`
	FailoverAttempts []FailoverAttempt   `json:"failover_attempts,omitempty"`
}

// FallbackCandidate is one remaining profile in a task's explicit fallback
// chain snapshotted at dispatch.
type FallbackCandidate struct {
	Profile string `json:"profile,omitempty"`
	Harness string `json:"harness,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
}

// FailoverAttempt records one previous harness/profile attempt that failed
// with a classified unavailability error before failing over.
type FailoverAttempt struct {
	Profile  string       `json:"profile,omitempty"`
	Harness  string       `json:"harness,omitempty"`
	Model    string       `json:"model,omitempty"`
	Effort   string       `json:"effort,omitempty"`
	Class    FailureClass `json:"class,omitempty"`
	Summary  string       `json:"summary,omitempty"`
	FailedAt time.Time    `json:"failed_at,omitzero"`
}

// FailureClass is the closed set of deterministic harness unavailability
// causes vexillum classifies from structured errors or terminal banners.
type FailureClass string

const (
	FailureQuotaExhausted     FailureClass = "quota_exhausted"
	FailureRateLimited        FailureClass = "rate_limited"
	FailureUnpaidSubscription FailureClass = "unpaid_subscription"
	FailureAuthFailed         FailureClass = "auth_failed"
	FailureStartupFailed      FailureClass = "startup_failed"
	FailureProviderOutage     FailureClass = "provider_outage"
)

// TaskFailure describes a classified harness failure recorded on a task.
type TaskFailure struct {
	Class      FailureClass `json:"class"`
	Summary    string       `json:"summary,omitempty"`
	Harness    string       `json:"harness,omitempty"`
	Model      string       `json:"model,omitempty"`
	Retryable  bool         `json:"retryable,omitempty"`
	ResetAt    time.Time    `json:"reset_at,omitzero"`
	DetectedAt time.Time    `json:"detected_at,omitzero"`
}

// Decision is the actual question a soldier asked when its task went
// StatusBlocked - not just the raw transcript prose it lives in - plus any
// options it offered and, once answered, the answer given and when. See
// Task.Decision's doc comment for how it's kept durable.
type Decision struct {
	Question   string       `json:"question"`
	Options    []string     `json:"options,omitempty"`
	AskedAt    time.Time    `json:"asked_at"`
	Answer     string       `json:"answer,omitempty"`
	AnsweredAt time.Time    `json:"answered_at,omitzero"`
	Kind       DecisionKind `json:"kind,omitempty"`

	// Dismissed marks a Decision the general cleared with "vx decide
	// --dismiss" instead of answering it: the task was never really
	// waiting (a false positive), so nothing was sent to the soldier and
	// Answer stays empty. AnsweredAt is still set, which is what stops the
	// same question from blocking the task again (see
	// internal/soldier.FinalTurnNeedsDecision). Purely additive, no
	// SchemaVersion bump needed.
	Dismissed bool `json:"dismissed,omitempty"`

	// QuestionID is the id of the question a DecisionKindAsk Decision
	// recorded (internal/piask.Question.ID), what an answer is addressed to
	// and what tells a question already answered or dismissed from a new
	// one. Empty for every other kind. Purely additive, no SchemaVersion
	// bump needed.
	QuestionID string `json:"question_id,omitempty"`
}

// DecisionKind distinguishes how a Decision's shape needs to be answered
// (internal/soldier.AnswerBlocked). DecisionKindModal came from Claude
// Code's AskUserQuestion selector overlay (internal/soldier.ParseAskUserQuestionModal)
// and is answered with a single raw key press - the option's rendered
// number, per Options' own order - never arrow navigation. Everything
// else (DecisionKindProse, including the zero value for an older or
// unset Decision) is answered as plain text through the normal prompt
// path, exactly as every Decision was answered before this field
// existed. DecisionKindAsk came from a question a Pi soldier put through
// vexillum's ask_user tool (internal/piask): it is answered through the file
// that tool waits on, and carries the question's id in Decision.QuestionID.
type DecisionKind string

const (
	DecisionKindProse DecisionKind = "prose"
	DecisionKindModal DecisionKind = "modal"
	DecisionKindAsk   DecisionKind = "ask"
)

// New creates a Task of the given kind with a fresh unique ID, in
// StatusPending.
func New(kind Kind, prompt string) (Task, error) {
	id, err := newID()
	if err != nil {
		return Task{}, fmt.Errorf("generating task id: %w", err)
	}
	now := time.Now().UTC()
	return Task{
		SchemaVersion: SchemaVersion,
		ID:            id,
		Kind:          kind,
		Prompt:        prompt,
		Status:        StatusPending,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, nil
}

func newID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// idPattern is the fixed shape newID produces: 16 lowercase hex
// characters (8 random bytes), and the only shape ValidateID accepts.
var idPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// ValidateID reports an error if id does not match the fixed format
// vexillum generates task IDs in. A task id that reaches this package
// from outside vexillum's own state (a CLI argument such as `vx
// land <task-id>`) is used to build a filesystem path (see taskPath) -
// every command that accepts a task id as external input must call
// ValidateID on it before that id touches the filesystem in any way, so
// that something like "../other-project" or a path separator is
// rejected with a clear error instead of silently escaping the intended
// directory.
func ValidateID(id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("invalid task id %q: expected 16 lowercase hex characters", id)
	}
	return nil
}

func tasksDir(projectRoot string) string {
	return filepath.Join(projectRoot, "tasks")
}

func taskPath(projectRoot, id string) string {
	return filepath.Join(tasksDir(projectRoot), id+".json")
}

// Save persists t to <project root>/tasks/<id>.json atomically: it writes
// to a temp file in the same directory and renames it into place, so a
// reader never observes a partially written file.
//
// Save only owns the fields Task declares. If the file already holds other
// top-level keys (written by a newer vexillum build whose Task has fields
// this one does not know), they are read back as raw JSON and written out
// unchanged, so a process running an older build can update a task without
// erasing what a newer one recorded. Keys Task does own are always replaced
// by t, including dropping the ones t leaves empty. Only top-level keys are
// preserved: unknown fields nested inside a known one (a Decision, an
// Amendment) are not.
func Save(projectRoot string, t Task) error {
	dir := tasksDir(projectRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating tasks directory: %w", err)
	}
	path := taskPath(projectRoot, t.ID)
	if err := atomicfile.WriteJSON(path, taskDocument{Task: t, extra: unknownFields(path)}); err != nil {
		return fmt.Errorf("saving task %s: %w", t.ID, err)
	}
	return nil
}

// Update is a locked read-modify-write of one task: it loads the task, hands
// it to fn, and saves it when fn reports true. The lock is an exclusive flock
// on <project root>/tasks/.lock, held across the load, fn and the save, so two
// Update calls on the same project never interleave - across processes too,
// which is the point: the sentinel and a command like "vx land" both move a
// task, and the one that loaded its copy first must not overwrite the other's
// write with it. fn sees the record as it is on disk right now, not a
// snapshot taken earlier, and must stay short (no herdr or git calls): it
// holds the lock for every task of the project.
//
// Only Update callers exclude each other; a plain Save takes no lock. A task
// that does not exist yields an error wrapping os.ErrNotExist without calling
// fn. Update reports whether it saved.
func Update(projectRoot, id string, fn func(*Task) (bool, error)) (bool, error) {
	unlock, err := lockTasks(projectRoot)
	if err != nil {
		return false, err
	}
	defer unlock()

	task, err := Load(projectRoot, id)
	if err != nil {
		return false, err
	}
	save, err := fn(&task)
	if err != nil || !save {
		return false, err
	}
	if err := Save(projectRoot, task); err != nil {
		return false, err
	}
	return true, nil
}

// lockTasks takes the exclusive lock Update holds. flock releases itself if
// the holding process dies mid-section, so a crash never leaves other callers
// blocked on a stale lock. The ".lock" name does not end in ".json", so List
// never mistakes it for a task.
func lockTasks(projectRoot string) (unlock func(), err error) {
	dir := tasksDir(projectRoot)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating tasks directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening tasks lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("locking tasks: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// ownedKeys is every top-level JSON key Task declares.
var ownedKeys = func() map[string]bool {
	keys := map[string]bool{}
	typ := reflect.TypeOf(Task{})
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}()

// unknownFields returns the top-level keys of the task file at path that Task
// does not own, as raw JSON. A missing, unreadable or unparsable file has
// nothing worth preserving (the next write replaces it whole) and yields nil.
func unknownFields(path string) map[string]json.RawMessage {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil
	}
	for k := range doc {
		if ownedKeys[k] {
			delete(doc, k)
		}
	}
	return doc
}

// taskDocument marshals a Task followed by the unknown keys it was read
// alongside, keeping the known fields in struct order.
type taskDocument struct {
	Task
	extra map[string]json.RawMessage
}

func (d taskDocument) MarshalJSON() ([]byte, error) {
	known, err := json.Marshal(d.Task)
	if err != nil {
		return nil, err
	}
	if len(d.extra) == 0 {
		return known, nil
	}
	keys := make([]string, 0, len(d.extra))
	for k := range d.extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// known is a non-empty object (schema_version is never omitted): reopen
	// it before its closing brace.
	out := bytes.TrimSuffix(known, []byte("}"))
	for _, k := range keys {
		name, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		out = append(out, ',')
		out = append(out, name...)
		out = append(out, ':')
		out = append(out, d.extra[k]...)
	}
	return append(out, '}'), nil
}

// Load reads and decodes the task with the given id. A corrupt or
// incomplete file, or one with an unsupported schema version, produces a
// clear error instead of a panic or garbage data.
func Load(projectRoot, id string) (Task, error) {
	path := taskPath(projectRoot, id)
	data, err := os.ReadFile(path)
	if err != nil {
		return Task{}, fmt.Errorf("reading task %s: %w", id, err)
	}
	return decodeTask(path, data)
}

func decodeTask(path string, data []byte) (Task, error) {
	var t Task
	if err := json.Unmarshal(data, &t); err != nil {
		return Task{}, fmt.Errorf("parsing %s: %w", path, err)
	}
	if t.ID == "" || t.Kind == "" {
		return Task{}, fmt.Errorf("%s: incomplete task (missing id or kind)", path)
	}
	if !schemaver.SupportedRange(t.SchemaVersion, OldestSchemaVersion, SchemaVersion) {
		return Task{}, fmt.Errorf("%s: unsupported schema version %d (expected %d to %d)", path, t.SchemaVersion, OldestSchemaVersion, SchemaVersion)
	}
	return t, nil
}

// Unreadable names a task file List could not load. Err already carries the
// file's path.
type Unreadable struct {
	Path string
	Err  error
}

// List returns every readable task found in <project root>/tasks/, sorted
// by ID, and one Unreadable for each task file it had to skip (corrupt,
// incomplete or written with an unsupported schema version). One bad file
// never hides the healthy tasks beside it, but it is never dropped
// silently either: the caller decides how to surface the skipped files.
// An empty or missing tasks directory yields an empty list, not an error;
// the error is only for a tasks directory that cannot be listed at all.
func List(projectRoot string) ([]Task, []Unreadable, error) {
	dir := tasksDir(projectRoot)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("listing tasks directory: %w", err)
	}

	var tasks []Task
	var skipped []Unreadable
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			skipped = append(skipped, Unreadable{Path: path, Err: fmt.Errorf("reading %s: %w", path, err)})
			continue
		}
		t, err := decodeTask(path, data)
		if err != nil {
			skipped = append(skipped, Unreadable{Path: path, Err: err})
			continue
		}
		tasks = append(tasks, t)
	}

	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	return tasks, skipped, nil
}
