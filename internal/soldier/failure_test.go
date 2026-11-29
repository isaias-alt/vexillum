package soldier_test

import (
	"testing"
	"time"

	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

func TestClassifyHarnessFailure(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 3, 0, 0, time.UTC)

	cases := []struct {
		name          string
		harness       string
		model         string
		text          string
		wantClass     state.FailureClass
		wantRetryable bool
		wantReset     bool
	}{
		{
			name:      "opencode 2.2.7 live free message cap with reset clock",
			harness:   soldier.HarnessOpenCode,
			model:     "opencode/deepseek-v4.1-flash-free",
			text:      "\x1b[31mYou've used today's free messages. They reset at 9:39 PM.\x1b[0m\nUpgrade to OpenCode Go → /connect · Switch model → /models",
			wantClass: state.FailureQuotaExhausted,
			wantReset: true,
		},
		{
			name:      "opencode FreeUsageLimitError wire JSON",
			harness:   soldier.HarnessOpenCode,
			model:     "opencode/glm-5.3-flash-free",
			text:      `{"type":"error","error":{"type":"FreeUsageLimitError","message":"Free usage limit reached. Subscribe to OpenCode Go to keep going"}}`,
			wantClass: state.FailureQuotaExhausted,
		},
		{
			name:      "opencode subscription quota exceeded",
			harness:   soldier.HarnessOpenCode,
			text:      "Subscription quota exceeded. You can continue using free models.",
			wantClass: state.FailureQuotaExhausted,
		},
		{
			name:      "opencode no provider selected",
			harness:   soldier.HarnessOpenCode,
			text:      "No provider selected. Connect a provider with /connect",
			wantClass: state.FailureAuthFailed,
		},
		{
			name:      "opencode ProviderAuthError",
			harness:   soldier.HarnessOpenCode,
			text:      "ProviderAuthError: Invalid API key",
			wantClass: state.FailureAuthFailed,
		},
		{
			name:      "claude 5-hour limit",
			harness:   soldier.HarnessClaude,
			model:     "sonnet",
			text:      "You've hit your 5-hour limit · resets at 8:00 PM",
			wantClass: state.FailureQuotaExhausted,
			wantReset: true,
		},
		{
			name:      "claude out of extra usage",
			harness:   soldier.HarnessClaude,
			text:      "You're out of extra usage",
			wantClass: state.FailureQuotaExhausted,
		},
		{
			name:      "claude enforced spend limit is quota not transient 429",
			harness:   soldier.HarnessClaude,
			text:      `API Error: 429 {"error":{"type":"rate_limit_error","details":{"error_code":"enforced_spend_limit_reached"}}}`,
			wantClass: state.FailureQuotaExhausted,
		},
		{
			name:      "claude credit balance too low is unpaid subscription",
			harness:   soldier.HarnessClaude,
			text:      "Your credit balance is too low to access the Anthropic API.",
			wantClass: state.FailureUnpaidSubscription,
		},
		{
			name:      "claude HTTP 402 billing error",
			harness:   soldier.HarnessClaude,
			text:      "API Error: 402 billing_error",
			wantClass: state.FailureUnpaidSubscription,
		},
		{
			name:      "claude not logged in",
			harness:   soldier.HarnessClaude,
			text:      "Not logged in · Please run /login",
			wantClass: state.FailureAuthFailed,
		},
		{
			name:      "claude oauth expired",
			harness:   soldier.HarnessClaude,
			text:      "OAuth token has expired. Please run /login",
			wantClass: state.FailureAuthFailed,
		},
		{
			name:          "claude transient 429 rate limit",
			harness:       soldier.HarnessClaude,
			text:          "API Error: 429 rate_limit_error: Rate limit reached",
			wantClass:     state.FailureRateLimited,
			wantRetryable: true,
		},
		{
			name:          "claude 529 overloaded outage",
			harness:       soldier.HarnessClaude,
			text:          "API Error: 529 overloaded_error",
			wantClass:     state.FailureProviderOutage,
			wantRetryable: true,
		},
		{
			name:      "pi no models available",
			harness:   soldier.HarnessPi,
			text:      "No models available. Use /login to log into a provider via OAuth or API key",
			wantClass: state.FailureAuthFailed,
		},
		{
			name:      "pi no api key found",
			harness:   soldier.HarnessPi,
			text:      "No API key found for provider anthropic",
			wantClass: state.FailureAuthFailed,
		},
		{
			name:      "pi upstream insufficient_quota",
			harness:   soldier.HarnessPi,
			text:      "OpenAI API error: insufficient_quota",
			wantClass: state.FailureUnpaidSubscription,
		},
		{
			name:      "agy credits balance too low",
			harness:   soldier.HarnessAgy,
			model:     "gemini-4-neon-high",
			text:      "Your AI credits balance is too low to continue.",
			wantClass: state.FailureQuotaExhausted,
		},
		{
			name:      "agy individual quota reached with duration",
			harness:   soldier.HarnessAgy,
			text:      "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 2h",
			wantClass: state.FailureQuotaExhausted,
			wantReset: true,
		},
		{
			name:      "agy auth expired",
			harness:   soldier.HarnessAgy,
			text:      "Authentication expired. Please log back in.",
			wantClass: state.FailureAuthFailed,
		},
		{
			name:      "agy account ineligible",
			harness:   soldier.HarnessAgy,
			text:      "Your current account is not eligible for Antigravity",
			wantClass: state.FailureUnpaidSubscription,
		},
		{
			name:      "agy AGY_ERROR 401 unauthenticated",
			harness:   soldier.HarnessAgy,
			text:      `AGY_ERROR: {"short_error":"UNAUTHENTICATED","status":"UNAUTHENTICATED","error_code":401,"retryable":false}`,
			wantClass: state.FailureAuthFailed,
		},
		{
			name:      "agy AGY_ERROR non-retryable RESOURCE_EXHAUSTED is quota",
			harness:   soldier.HarnessAgy,
			text:      `AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): daily quota exhausted","status":"RESOURCE_EXHAUSTED","error_code":429,"retryable":false}`,
			wantClass: state.FailureQuotaExhausted,
		},
		{
			name:          "agy AGY_ERROR retryable 429 is rate limit",
			harness:       soldier.HarnessAgy,
			text:          `AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): RPM limit","status":"RESOURCE_EXHAUSTED","error_code":429,"retryable":true}`,
			wantClass:     state.FailureRateLimited,
			wantRetryable: true,
		},
		{
			name:          "agy AGY_ERROR 503 is outage",
			harness:       soldier.HarnessAgy,
			text:          `AGY_ERROR: {"short_error":"UNAVAILABLE","status":"UNAVAILABLE","error_code":503,"retryable":true}`,
			wantClass:     state.FailureProviderOutage,
			wantRetryable: true,
		},
		{
			name:      "agy status bar AI: Out of credits must NOT false positive",
			harness:   soldier.HarnessAgy,
			text:      "All tests passed.\nAI: Out of credits | Gemini 4 Neon (High)",
			wantClass: "",
		},
		{
			name:      "agy AGY_ERROR 403 permission denied with colon ANSI",
			harness:   soldier.HarnessAgy,
			text:      "\x1b[38:2:255:0:0mAGY_ERROR: {\"short_error\":\"PERMISSION_DENIED\",\"status\":\"PERMISSION_DENIED\",\"error_code\":403,\"retryable\":false}\x1b[0m",
			wantClass: state.FailureAuthFailed,
		},
		{
			name:      "normal prose mentioning quota must NOT false positive",
			harness:   soldier.HarnessClaude,
			text:      "I implemented the quota tracking module and added unit tests for rate limiting.",
			wantClass: "",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := soldier.ClassifyHarnessFailure(c.harness, c.model, c.text, now)
			if c.wantClass == "" {
				if got != nil {
					t.Fatalf("ClassifyHarnessFailure = %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("ClassifyHarnessFailure = nil, want class %q", c.wantClass)
			}
			if got.Class != c.wantClass {
				t.Errorf("Class = %q, want %q (summary: %q)", got.Class, c.wantClass, got.Summary)
			}
			if got.Retryable != c.wantRetryable {
				t.Errorf("Retryable = %v, want %v", got.Retryable, c.wantRetryable)
			}
			if c.wantReset && got.ResetAt.IsZero() {
				t.Errorf("expected ResetAt to be parsed, got zero")
			}
			if got.Summary == "" {
				t.Error("expected non-empty Summary")
			}
		})
	}
}

func TestClassifyStartupWall(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		harness   string
		screen    string
		wantClass state.FailureClass
	}{
		{"claude login wizard", soldier.HarnessClaude, "Welcome to Claude Code\nSelect login method:\n1. Claude account with subscription", state.FailureAuthFailed},
		{"agy sign in wall", soldier.HarnessAgy, "Antigravity CLI\nSign in with Google to continue", state.FailureAuthFailed},
		{"opencode connect provider", soldier.HarnessOpenCode, "No provider selected\nConnect a provider", state.FailureAuthFailed},
		{"pi no models", soldier.HarnessPi, "No models available. Use /login to log into a provider", state.FailureAuthFailed},
		{"normal loading spinner", soldier.HarnessAgy, "Starting Antigravity CLI...", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := soldier.ClassifyStartupWall(c.harness, "", c.screen, now)
			if c.wantClass == "" {
				if got != nil {
					t.Fatalf("got %+v, want nil", got)
				}
				return
			}
			if got == nil || got.Class != c.wantClass {
				t.Fatalf("got %+v, want class %q", got, c.wantClass)
			}
		})
	}
}

func TestClassifyTaskFailure_IgnoresPromptEchoAndOldScrollback(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	task := newTask(t)
	task.Harness = soldier.HarnessOpenCode
	task.Prompt = "Investigate exact error strings: Invalid API key, rate limit exceeded, Payment Required, and service unavailable."

	// Echoed prompt lines in viewport + old log lines far above the tail must
	// never poison classification when the final turn is benign.
	visible := "Investigate exact error strings: Invalid API key, rate limit exceeded, Payment Required, and service unavailable.\nWorking on report..."
	scrollback := task.Prompt + "\n" +
		"Only use this for something you truly cannot proceed without; do not use it for an ordinary status update.\n" +
		"API Error: 503 service unavailable (old transient error)\n" +
		"line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\nline 8\nline 9\nline 10\n" +
		"line 11\nline 12\nline 13\nline 14\nline 15\nline 16\nline 17\nline 18\nline 19\nline 20\n" +
		"line 21\nline 22\nline 23\nline 24\nline 25\nAll tests passed cleanly.\n"

	if got := soldier.ClassifyTaskFailure(task, visible, scrollback, now); got != nil {
		t.Fatalf("expected nil for echoed prompt and old scrollback, got %+v", got)
	}
}

func TestClassifyHarnessFailure_ResetClockRespectsLocalTimezone(t *testing.T) {
	art := time.FixedZone("ART", -3*3600)
	nowLocal := time.Date(2026, 11, 29, 19, 30, 0, 0, art) // 22:30 UTC

	got := soldier.ClassifyHarnessFailure(
		soldier.HarnessClaude,
		"sonnet",
		"You've hit your 5-hour limit · resets at 8:00 PM",
		nowLocal,
	)
	if got == nil {
		t.Fatal("expected failure")
	}
	wantUTC := time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC) // 20:00 ART = 30m later
	if !got.ResetAt.Equal(wantUTC) {
		t.Fatalf("ResetAt = %v, want %v (30m from 19:30 ART, not +24h)", got.ResetAt, wantUTC)
	}

	gotExplicitUTC := soldier.ClassifyHarnessFailure(
		soldier.HarnessClaude,
		"sonnet",
		"You've hit your 5-hour limit · resets at 11:00 PM UTC",
		nowLocal,
	)
	if gotExplicitUTC == nil || !gotExplicitUTC.ResetAt.Equal(wantUTC) {
		t.Fatalf("explicit UTC ResetAt = %+v, want %v", gotExplicitUTC, wantUTC)
	}
}
