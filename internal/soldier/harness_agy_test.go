package soldier_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/isaias-alt/vexillum/internal/soldier"
	"github.com/isaias-alt/vexillum/internal/state"
)

func agyTask(t *testing.T, model, effort string) state.Task {
	t.Helper()
	task := newTask(t)
	task.Harness = soldier.HarnessAgy
	task.Model = model
	task.Effort = effort
	return task
}

func TestAgyHarness_Registry(t *testing.T) {
	h, err := soldier.HarnessFor(soldier.HarnessAgy)
	if err != nil {
		t.Fatalf("HarnessFor(agy): %v", err)
	}
	if _, ok := h.(soldier.AgyHarness); !ok {
		t.Fatalf("HarnessFor(agy) = %T, want AgyHarness", h)
	}
	if h.Binary() != "agy" {
		t.Errorf("Binary = %q, want agy", h.Binary())
	}
	if h.HerdrAgentKind() != "agy" {
		t.Errorf("HerdrAgentKind = %q, want agy", h.HerdrAgentKind())
	}
	if want := []string{"--dangerously-skip-permissions"}; !slices.Equal(h.HerdrExtraArgs(), want) {
		t.Errorf("HerdrExtraArgs = %v, want %v", h.HerdrExtraArgs(), want)
	}
	if h.QuestionModal() {
		t.Error("QuestionModal = true, want false")
	}
	td := h.TrustDialog()
	if td.Marker == "" || len(td.Keys) == 0 {
		t.Errorf("TrustDialog = %+v, want non-empty marker and keys for agy workspace trust", td)
	}
}

func TestAgyHarness_ValidateModelEffort(t *testing.T) {
	cases := []struct {
		name    string
		model   string
		effort  string
		wantErr bool
	}{
		{"both empty", "", "", false},
		{"gemini model with effort", "gemini-4-neon-high", "high", false},
		{"gemini flash model", "gemini-3.8-flash-low", "low", false},
		{"claude on agy", "claude-sonnet-5-5-medium", "medium", false},
		{"gpt-oss model", "gpt-oss-120b-medium", "xhigh", false},
		{"max effort", "gemini-4-hydrogen-xhigh", "max", false},
		{"custom gateway slash model", "vertex/gemini-4-neon", "", false},
		{"model with whitespace", "Gemini 4 Neon", "", true},
		{"model starting with dash", "--bad-flag", "", true},
		{"unknown effort", "gemini-4-neon-high", "ultra", true},
		{"pi-only effort rejected", "", "minimal", true},
		{"effort off rejected", "", "off", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := soldier.ValidateModelEffort(soldier.HarnessAgy, c.model, c.effort)
			if c.wantErr && err == nil {
				t.Fatal("expected an error")
			}
			if !c.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestAgyHarness_Launch(t *testing.T) {
	t.Run("model and effort", func(t *testing.T) {
		spec, err := soldier.AgyHarness{}.Launch(agyTask(t, "gemini-4-neon-high", "xhigh"))
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		want := []string{"--model", "gemini-4-neon-high", "--effort", "xhigh"}
		if !slices.Equal(spec.Args, want) {
			t.Errorf("Args = %v, want %v", spec.Args, want)
		}
		if spec.Prepare != nil {
			t.Error("Prepare must be nil for agy")
		}
	})

	t.Run("defaults omitted", func(t *testing.T) {
		spec, err := soldier.AgyHarness{}.Launch(agyTask(t, "", ""))
		if err != nil {
			t.Fatalf("Launch: %v", err)
		}
		if len(spec.Args) != 0 {
			t.Errorf("Args = %v, want empty", spec.Args)
		}
	})
}

func TestAgyHarness_Command(t *testing.T) {
	task := agyTask(t, "gemini-4-carbon-medium", "medium")
	spec, err := soldier.HarnessCommand(soldier.HarnessAgy, task)
	if err != nil {
		t.Fatalf("HarnessCommand: %v", err)
	}
	if spec.Command != "agy" {
		t.Errorf("Command = %q, want agy", spec.Command)
	}
	want := []string{
		"-p", task.Prompt,
		"--output-format", "json",
		"--dangerously-skip-permissions",
		"--disable-slash-commands",
		"--model", "gemini-4-carbon-medium",
		"--effort", "medium",
	}
	if !slices.Equal(spec.Args, want) {
		t.Errorf("Args = %v, want %v", spec.Args, want)
	}
	if spec.ParseOutput == nil {
		t.Fatal("ParseOutput must be set for agy JSON print output")
	}
}

func TestParseAgyPrintOutput(t *testing.T) {
	t.Run("success envelope", func(t *testing.T) {
		raw := `{"conversation_id":"20e3bba6","status":"SUCCESS","response":"ok\n","duration_seconds":1.2,"num_turns":1}`
		got, err := soldier.ParseAgyPrintOutput(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "ok\n" {
			t.Errorf("got %q, want %q", got, "ok\n")
		}
	})

	t.Run("success envelope with leading log lines", func(t *testing.T) {
		raw := "I1129 starting server\n" +
			`{"conversation_id":"abc","status":"SUCCESS","response":"done"}` + "\n"
		got, err := soldier.ParseAgyPrintOutput(raw)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "done" {
			t.Errorf("got %q, want done", got)
		}
	})

	t.Run("error envelope", func(t *testing.T) {
		raw := "error: invalid model\n" +
			`{"conversation_id":"","status":"ERROR","response":"","error":"model foo is not recognized","finished_reason":"error"}`
		_, err := soldier.ParseAgyPrintOutput(raw)
		if err == nil {
			t.Fatal("expected error for status=ERROR")
		}
		if !strings.Contains(err.Error(), "model foo is not recognized") {
			t.Errorf("error = %q, want model error detail", err)
		}
	})

	t.Run("print timeout finished_reason", func(t *testing.T) {
		raw := `{"conversation_id":"abc","status":"ERROR","response":"partial","error":"","finished_reason":"print_timeout"}`
		_, err := soldier.ParseAgyPrintOutput(raw)
		if err == nil || !strings.Contains(err.Error(), "print_timeout") {
			t.Errorf("error = %v, want print_timeout", err)
		}
	})

	t.Run("AGY_ERROR line fallback", func(t *testing.T) {
		raw := `AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): quota exceeded","status":"RESOURCE_EXHAUSTED","error_code":429}`
		_, err := soldier.ParseAgyPrintOutput(raw)
		if err == nil || !strings.Contains(err.Error(), "RESOURCE_EXHAUSTED") {
			t.Errorf("error = %v, want RESOURCE_EXHAUSTED", err)
		}
	})

	t.Run("plain non-json output fails clearly", func(t *testing.T) {
		_, err := soldier.ParseAgyPrintOutput("unexpected text without json")
		if err == nil {
			t.Fatal("expected error for non-JSON output")
		}
	})
}
