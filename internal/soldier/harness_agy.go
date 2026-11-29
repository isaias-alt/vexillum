package soldier

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/isaias-alt/vexillum/internal/state"
)

// AgyHarness is the Harness for the `agy` CLI (Google Antigravity CLI), both
// one-shot (Command, used by the tribunal's reviewer and fixer) and
// interactive inside a herdr pane (HerdrAgentKind/HerdrExtraArgs, used by
// RunInHerdr).
//
// Checked against agy 1.5.16 and herdr 0.9.5 (`herdr agent start --kind agy`
// and `herdr integration install antigravity-cli`). Unlike OpenCode, agy is a
// single 1.x CLI generation and accepts --model and --effort directly in both
// interactive and print (-p) modes.
type AgyHarness struct{}

const (
	agyBinary            = "agy"
	agyHerdrAgentKind    = "agy"
	agySkipPermissionArg = "--dangerously-skip-permissions"
)

var agyHerdrExtraArgs = []string{agySkipPermissionArg}

// agyAllowedEfforts are the values of agy's --effort flag from `agy --help`.
var agyAllowedEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// agyModelID is a shape-only check for agy model slugs: starts with an
// alphanumeric character and contains no whitespace (models vary per plan,
// auth mode, and custom enterprise gateway; run `agy models` to list them).
var agyModelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

func (AgyHarness) Binary() string {
	return agyBinary
}

// ValidateModelEffort checks effort against agy's --effort values and model by
// shape only: agy's available models depend on the account plan, auth mode
// (OAuth, GEMINI_API_KEY, ADC), and enterprise gateway configuration.
func (AgyHarness) ValidateModelEffort(model, effort string) error {
	if model != "" && !agyModelID.MatchString(model) {
		return fmt.Errorf("model %q for harness agy must be a model slug with no spaces, for example gemini-4-neon-high or claude-sonnet-5-5-medium (run 'agy models' to see what is available)", model)
	}
	if effort != "" && !isAgyEffort(effort) {
		return fmt.Errorf("unknown effort %q for harness agy (expected one of %s)", effort, strings.Join(agyAllowedEfforts, ", "))
	}
	return nil
}

func isAgyEffort(s string) bool {
	for _, level := range agyAllowedEfforts {
		if level == s {
			return true
		}
	}
	return false
}

// Launch passes the task's model and effort as agy's own flags.
func (h AgyHarness) Launch(task state.Task) (LaunchSpec, error) {
	return LaunchSpec{Args: h.ModelEffortArgs(task)}, nil
}

// ModelEffortArgs builds --model and --effort flags for task, omitting unset
// values. Shared between Launch and Command.
func (AgyHarness) ModelEffortArgs(task state.Task) []string {
	var args []string
	if task.Model != "" {
		args = append(args, "--model", task.Model)
	}
	if task.Effort != "" {
		args = append(args, "--effort", task.Effort)
	}
	return args
}

// Command builds the one-shot CommandSpec for tribunal runs through `agy -p`.
// --disable-slash-commands prevents a prompt starting with "/" from expanding
// as a slash command or skill, and --output-format json gives ParseAgyPrintOutput
// a structured envelope that catches non-fatal exit-0 error cases as well as
// exit-3 API/model failures. opts.ReadOnly is ignored (like Claude and
// OpenCode): agy's --mode plan shifts the session into plan-review behavior
// rather than returning a plain verdict, so read-only callers rely on their
// prompt.
func (h AgyHarness) Command(task state.Task, _ CommandOptions) CommandSpec {
	args := []string{
		"-p", task.Prompt,
		"--output-format", "json",
		agySkipPermissionArg,
		"--disable-slash-commands",
	}
	args = append(args, h.ModelEffortArgs(task)...)
	return CommandSpec{
		Command:     agyBinary,
		Args:        args,
		ParseOutput: ParseAgyPrintOutput,
	}
}

func (AgyHarness) HerdrAgentKind() string {
	return agyHerdrAgentKind
}

func (AgyHarness) HerdrExtraArgs() []string {
	return append([]string{}, agyHerdrExtraArgs...)
}

// TrustDialog is agy's first-run workspace trust prompt for a new camp
// worktree. The default focused choice is to trust the project, confirmed
// with Enter.
func (AgyHarness) TrustDialog() TrustDialog {
	return TrustDialog{Marker: "do you trust the contents of this project", Keys: []string{"enter"}}
}

// QuestionModal is false: agy's ask_question UI is not Claude Code's
// AskUserQuestion selector, so blocked soldiers fall back to prose/free text.
func (AgyHarness) QuestionModal() bool {
	return false
}

// agyPrintEnvelope is the JSON object `agy -p --output-format json` writes to
// stdout at turn end.
type agyPrintEnvelope struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
	FinishedReason string `json:"finished_reason"`
}

// agyErrorPayload is the JSON payload after the `AGY_ERROR: ` prefix emitted
// on API/quota/model failures.
type agyErrorPayload struct {
	ShortError string `json:"short_error"`
	Status     string `json:"status"`
	ErrorCode  int    `json:"error_code"`
	Retryable  bool   `json:"retryable"`
}

// ParseAgyPrintOutput extracts the final response text from `agy -p
// --output-format json` output, or returns a clear error when the envelope
// reports status != "SUCCESS", a non-empty error/finished_reason, or an
// AGY_ERROR line. Non-JSON log lines preceding the final JSON object are
// ignored.
func ParseAgyPrintOutput(stdout string) (string, error) {
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "{") {
			var env agyPrintEnvelope
			if err := json.Unmarshal([]byte(line), &env); err == nil && (env.Status != "" || env.Error != "" || env.FinishedReason != "") {
				if strings.EqualFold(env.Status, "SUCCESS") && env.Error == "" && (env.FinishedReason == "" || env.FinishedReason == "normal") {
					return env.Response, nil
				}
				detail := strings.TrimSpace(env.Error)
				if detail == "" && env.FinishedReason != "" {
					detail = env.FinishedReason
				}
				if detail == "" {
					detail = env.Status
				}
				return "", fmt.Errorf("agy print failed: %s", detail)
			}
		}
		if rest, ok := strings.CutPrefix(line, "AGY_ERROR:"); ok {
			rest = strings.TrimSpace(rest)
			var payload agyErrorPayload
			if err := json.Unmarshal([]byte(rest), &payload); err == nil {
				detail := strings.TrimSpace(payload.ShortError)
				if detail == "" {
					detail = payload.Status
				}
				if detail != "" {
					return "", fmt.Errorf("agy error: %s", detail)
				}
			}
			return "", fmt.Errorf("agy error: %s", rest)
		}
	}
	return "", fmt.Errorf("agy print produced no JSON result envelope")
}
