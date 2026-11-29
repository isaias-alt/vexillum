package soldier

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/isaias-alt/vexillum/internal/state"
)

// HarnessFailureError wraps a launch or startup error with its deterministic
// TaskFailure classification so failHerdrTask and callers can inspect it
// without re-scraping raw strings.
type HarnessFailureError struct {
	Failure *state.TaskFailure
	Cause   error
}

func (e *HarnessFailureError) Error() string {
	if e.Failure != nil && e.Failure.Summary != "" {
		return fmt.Sprintf("harness %s unavailable (%s): %s", e.Failure.Harness, e.Failure.Class, e.Failure.Summary)
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "harness unavailable"
}

func (e *HarnessFailureError) Unwrap() error {
	return e.Cause
}

// ExtractHarnessFailure returns the classified TaskFailure from err if it
// wraps a *HarnessFailureError, else falls back to classifying err.Error().
func ExtractHarnessFailure(harness, model string, err error, now time.Time) *state.TaskFailure {
	if err == nil {
		return nil
	}
	var hfe *HarnessFailureError
	if errors.As(err, &hfe) && hfe.Failure != nil {
		cp := *hfe.Failure
		if cp.Harness == "" {
			cp.Harness = harness
		}
		if cp.Model == "" {
			cp.Model = model
		}
		return &cp
	}
	return ClassifyHarnessFailure(harness, model, err.Error(), now)
}

var failureANSIR = regexp.MustCompile(`\x1b\[[0-9;:?<>=]*[a-zA-Z]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

func stripFailureANSI(s string) string {
	return failureANSIR.ReplaceAllString(s, "")
}

type failurePattern struct {
	needle    string
	class     state.FailureClass
	retryable bool
}

// Ordered from most specific hard unavailability to transient rate-limit and
// provider outages. Checking hard quota/billing/auth before generic 429 avoids
// misclassifying hard daily/weekly/spend caps that reuse HTTP 429.
var quotaPatterns = []failurePattern{
	{needle: "you've used today's free messages", class: state.FailureQuotaExhausted},
	{needle: "free usage limit reached", class: state.FailureQuotaExhausted},
	{needle: "freeusagelimiterror", class: state.FailureQuotaExhausted},
	{needle: "subscription quota exceeded", class: state.FailureQuotaExhausted},
	{needle: "you've hit your limit", class: state.FailureQuotaExhausted},
	{needle: "you've hit your 5-hour limit", class: state.FailureQuotaExhausted},
	{needle: "you've hit your weekly limit", class: state.FailureQuotaExhausted},
	{needle: "claude ai usage limit reached", class: state.FailureQuotaExhausted},
	{needle: "you're out of extra usage", class: state.FailureQuotaExhausted},
	{needle: "enforced_spend_limit_reached", class: state.FailureQuotaExhausted},
	{needle: "your ai credits balance is too low to continue", class: state.FailureQuotaExhausted},
	{needle: "individual quota reached", class: state.FailureQuotaExhausted},
	{needle: "daily quota exhausted", class: state.FailureQuotaExhausted},
	{needle: "weekly limit reached", class: state.FailureQuotaExhausted},
	{needle: "monthly spend limit", class: state.FailureQuotaExhausted},
	{needle: "quota_exceeded", class: state.FailureQuotaExhausted},
	{needle: "quota exceeded", class: state.FailureQuotaExhausted},
	{needle: "resource_exhausted", class: state.FailureQuotaExhausted},
}

var billingPatterns = []failurePattern{
	{needle: "credit balance is too low", class: state.FailureUnpaidSubscription},
	{needle: "your credit balance is too low", class: state.FailureUnpaidSubscription},
	{needle: "billing_error", class: state.FailureUnpaidSubscription},
	{needle: "account_on_hold", class: state.FailureUnpaidSubscription},
	{needle: "api error: 402", class: state.FailureUnpaidSubscription},
	{needle: "payment required", class: state.FailureUnpaidSubscription},
	{needle: "billing_hard_limit", class: state.FailureUnpaidSubscription},
	{needle: "insufficient_quota", class: state.FailureUnpaidSubscription},
	{needle: "not eligible for antigravity", class: state.FailureUnpaidSubscription},
	{needle: "eligibility check failed", class: state.FailureUnpaidSubscription},
	{needle: "upgrade to opencode go", class: state.FailureUnpaidSubscription},
	{needle: "subscribe to opencode go", class: state.FailureUnpaidSubscription},
	{needle: "subscription required", class: state.FailureUnpaidSubscription},
	{needle: "subscription inactive", class: state.FailureUnpaidSubscription},
}

var authPatterns = []failurePattern{
	{needle: "not logged in", class: state.FailureAuthFailed},
	{needle: "invalid api key", class: state.FailureAuthFailed},
	{needle: "oauth token has expired", class: state.FailureAuthFailed},
	{needle: "authentication_failed", class: state.FailureAuthFailed},
	{needle: "authentication_error", class: state.FailureAuthFailed},
	{needle: "cloud_credential_error", class: state.FailureAuthFailed},
	{needle: "oauth_org_not_allowed", class: state.FailureAuthFailed},
	{needle: "api error: 401", class: state.FailureAuthFailed},
	{needle: "providerautherror", class: state.FailureAuthFailed},
	{needle: "no provider selected", class: state.FailureAuthFailed},
	{needle: "connect a provider", class: state.FailureAuthFailed},
	{needle: "no models available", class: state.FailureAuthFailed},
	{needle: "no api key found", class: state.FailureAuthFailed},
	{needle: "no api key for provider", class: state.FailureAuthFailed},
	{needle: "authentication expired. please log back in", class: state.FailureAuthFailed},
	{needle: "authentication required", class: state.FailureAuthFailed},
	{needle: "sign in with google", class: state.FailureAuthFailed},
	{needle: "select login method", class: state.FailureAuthFailed},
	{needle: "provider.no-route", class: state.FailureAuthFailed},
}

var rateLimitPatterns = []failurePattern{
	{needle: "api error: 429", class: state.FailureRateLimited, retryable: true},
	{needle: "rate_limit_error", class: state.FailureRateLimited, retryable: true},
	{needle: "rate limit reached", class: state.FailureRateLimited, retryable: true},
	{needle: "rate limit exceeded", class: state.FailureRateLimited, retryable: true},
	{needle: "too many requests", class: state.FailureRateLimited, retryable: true},
}

var outagePatterns = []failurePattern{
	{needle: "api error: 529", class: state.FailureProviderOutage, retryable: true},
	{needle: "overloaded_error", class: state.FailureProviderOutage, retryable: true},
	{needle: "api error: 500", class: state.FailureProviderOutage, retryable: true},
	{needle: "api error: 502", class: state.FailureProviderOutage, retryable: true},
	{needle: "api error: 503", class: state.FailureProviderOutage, retryable: true},
	{needle: "api error: 504", class: state.FailureProviderOutage, retryable: true},
	{needle: "network connection lost", class: state.FailureProviderOutage, retryable: true},
	{needle: "service unavailable", class: state.FailureProviderOutage, retryable: true},
}

// ClassifyHarnessFailure deterministically inspects terminal output or error
// text for a known harness unavailability signal across Claude Code, OpenCode,
// Pi, and Antigravity (agy). Returns nil when no known signal is present so
// normal prose or benign errors are never misclassified.
func ClassifyHarnessFailure(harness, model, text string, now time.Time) *state.TaskFailure {
	clean := stripFailureANSI(text)
	if strings.TrimSpace(clean) == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}

	// Filter out known false-positive status bar lines before scanning.
	filtered := filterBenignStatusLines(harness, clean)
	if strings.TrimSpace(filtered) == "" {
		return nil
	}

	// 1. Structured AGY_ERROR JSON takes precedence for agy.
	if f := classifyAgyErrorLine(harness, model, filtered, now); f != nil {
		return f
	}

	// 2. Hard quota exhaustion before billing/429 (some quota banners also
	// carry an "Upgrade ..." CTA or HTTP 429 code).
	for _, group := range [][]failurePattern{
		quotaPatterns,
		billingPatterns,
		authPatterns,
		rateLimitPatterns,
		outagePatterns,
	} {
		if f := matchPatternGroup(harness, model, filtered, group, now); f != nil {
			return f
		}
	}
	return nil
}

// ClassifyTaskFailure scopes failure classification to avoid false positives
// from echoed dispatch prompts or earlier scrollback reads: it checks the live
// visible viewport first (minus any lines verbatim from task.Prompt), and then
// checks only the trailing 25 non-empty lines after the dispatch prompt in
// scrollback.
func ClassifyTaskFailure(task state.Task, visible, scrollback string, now time.Time) *state.TaskFailure {
	if now.IsZero() {
		now = time.Now()
	}
	if vis := stripPromptLines(stripFailureANSI(visible), task.Prompt); strings.TrimSpace(vis) != "" {
		if f := ClassifyHarnessFailure(task.Harness, task.Model, vis, now); f != nil {
			return f
		}
	}
	post := afterDispatchPrompt(stripFailureANSI(scrollback))
	tail := tailNonEmptyLines(stripPromptLines(post, task.Prompt), 25)
	if strings.TrimSpace(tail) == "" {
		return nil
	}
	return ClassifyHarnessFailure(task.Harness, task.Model, tail, now)
}

func stripPromptLines(text, prompt string) string {
	if strings.TrimSpace(prompt) == "" || strings.TrimSpace(text) == "" {
		return text
	}
	lowPrompt := strings.ToLower(prompt)
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		// Strip lines that are verbatim fragments of the dispatched prompt
		// echoed back by the terminal (for example a scout prompt listing
		// error phrases to investigate).
		if len(trimmed) >= 12 && strings.Contains(lowPrompt, strings.ToLower(trimmed)) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func tailNonEmptyLines(text string, limit int) string {
	lines := strings.Split(text, "\n")
	var nonEmpty []string
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			nonEmpty = append(nonEmpty, l)
		}
	}
	if len(nonEmpty) > limit {
		nonEmpty = nonEmpty[len(nonEmpty)-limit:]
	}
	return strings.Join(nonEmpty, "\n")
}

// ClassifyStartupWall detects interactive login, onboarding, or eligibility
// walls shown on screen when herdr reports agent_not_ready at startup, letting
// startAgentOnce fail fast instead of waiting out notReadyPollWindow.
func ClassifyStartupWall(harness, model, screen string, now time.Time) *state.TaskFailure {
	f := ClassifyHarnessFailure(harness, model, screen, now)
	if f == nil {
		return nil
	}
	switch f.Class {
	case state.FailureAuthFailed, state.FailureUnpaidSubscription, state.FailureQuotaExhausted:
		return f
	default:
		return nil
	}
}

func filterBenignStatusLines(harness, clean string) string {
	lines := strings.Split(clean, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		low := strings.ToLower(strings.TrimSpace(line))
		// agy status bars can display "AI: Out of credits" even while normal
		// plan quota is healthy (reported in agy changelog 1.5.12/1.5.14).
		if strings.Contains(low, "ai: out of credits") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func classifyAgyErrorLine(harness, model, text string, now time.Time) *state.TaskFailure {
	for _, line := range strings.Split(text, "\n") {
		idx := strings.Index(line, "AGY_ERROR:")
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(line[idx+len("AGY_ERROR:"):])
		var payload agyErrorPayload
		if err := json.Unmarshal([]byte(rest), &payload); err != nil {
			continue
		}
		summary := strings.TrimSpace(payload.ShortError)
		if summary == "" {
			summary = payload.Status
		}
		low := strings.ToLower(summary + " " + payload.Status)
		switch {
		case payload.ErrorCode == 401 || payload.ErrorCode == 403 || strings.EqualFold(payload.Status, "UNAUTHENTICATED") || strings.EqualFold(payload.Status, "PERMISSION_DENIED"):
			return newTaskFailure(state.FailureAuthFailed, summary, harness, model, false, time.Time{}, now)
		case payload.ErrorCode == 402:
			return newTaskFailure(state.FailureUnpaidSubscription, summary, harness, model, false, time.Time{}, now)
		case payload.ErrorCode == 429 || strings.EqualFold(payload.Status, "RESOURCE_EXHAUSTED"):
			if !payload.Retryable || strings.Contains(low, "daily") || strings.Contains(low, "weekly") || strings.Contains(low, "credits") || strings.Contains(low, "spend") {
				return newTaskFailure(state.FailureQuotaExhausted, summary, harness, model, false, parseResetTime(text, now), now)
			}
			return newTaskFailure(state.FailureRateLimited, summary, harness, model, true, parseResetTime(text, now), now)
		case payload.ErrorCode >= 500 && payload.ErrorCode <= 599:
			return newTaskFailure(state.FailureProviderOutage, summary, harness, model, true, time.Time{}, now)
		}
	}
	return nil
}

func matchPatternGroup(harness, model, text string, patterns []failurePattern, now time.Time) *state.TaskFailure {
	lines := strings.Split(text, "\n")
	for _, p := range patterns {
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if strings.Contains(strings.ToLower(trimmed), p.needle) {
				var resetAt time.Time
				if p.class == state.FailureQuotaExhausted || p.class == state.FailureRateLimited {
					resetAt = parseResetTime(text, now)
				}
				return newTaskFailure(p.class, truncateRunes(trimmed, 180), harness, model, p.retryable, resetAt, now)
			}
		}
	}
	return nil
}

func newTaskFailure(class state.FailureClass, summary, harness, model string, retryable bool, resetAt, now time.Time) *state.TaskFailure {
	if harness == "" {
		harness = HarnessClaude
	}
	return &state.TaskFailure{
		Class:      class,
		Summary:    summary,
		Harness:    harness,
		Model:      model,
		Retryable:  retryable,
		ResetAt:    resetAt,
		DetectedAt: now.UTC(),
	}
}

var (
	resetClockR    = regexp.MustCompile(`(?i)resets?\s+at\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)(?:\s*\(?(utc|gmt)\)?)?`)
	resetDurationR = regexp.MustCompile(`(?i)resets?\s+in\s+(\d+)\s*(h|hr|hrs|hours?|m|min|mins|minutes?)`)
)

// parseResetTime extracts a best-effort reset timestamp from messages such as
// "They reset at 9:39 PM" or "Resets in 2h". Unqualified clock times are
// interpreted in now's location (local wall clock when callers pass time.Now())
// unless UTC/GMT is explicit, and returned in UTC.
func parseResetTime(text string, now time.Time) time.Time {
	if m := resetDurationR.FindStringSubmatch(text); m != nil {
		n, err := strconv.Atoi(m[1])
		if err == nil && n > 0 {
			unit := strings.ToLower(m[2])
			if strings.HasPrefix(unit, "h") {
				return now.UTC().Add(time.Duration(n) * time.Hour)
			}
			return now.UTC().Add(time.Duration(n) * time.Minute)
		}
	}
	if m := resetClockR.FindStringSubmatch(text); m != nil {
		hour, err := strconv.Atoi(m[1])
		if err != nil || hour < 1 || hour > 12 {
			return time.Time{}
		}
		minute := 0
		if m[2] != "" {
			minute, err = strconv.Atoi(m[2])
			if err != nil || minute < 0 || minute > 59 {
				return time.Time{}
			}
		}
		ampm := strings.ToLower(m[3])
		if ampm == "pm" && hour != 12 {
			hour += 12
		} else if ampm == "am" && hour == 12 {
			hour = 0
		}
		loc := now.Location()
		ref := now
		if m[4] != "" {
			loc = time.UTC
			ref = now.UTC()
		}
		candidate := time.Date(ref.Year(), ref.Month(), ref.Day(), hour, minute, 0, 0, loc)
		if !candidate.After(ref) {
			candidate = candidate.Add(24 * time.Hour)
		}
		return candidate.UTC()
	}
	return time.Time{}
}
