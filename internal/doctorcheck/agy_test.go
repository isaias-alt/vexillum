package doctorcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const agyProfile = `{"profiles": {"agy-scout": {"model": "gemini-4-neon-high", "effort": "high", "when": "x", "harness": "agy"}}}`

func TestAgyChecks_NothingWithoutAgyOrProfile(t *testing.T) {
	t.Setenv("PATH", binDir(t, map[string]string{"herdr": "exit 0"}))
	if got := AgyChecks(projectWithProfiles(t, ""), t.TempDir(), t.TempDir(), false, nil); len(got) != 0 {
		t.Errorf("expected no Agy checks, got %s", names(got))
	}
}

func TestAgyChecks_ProfileWithoutBinaryWarns(t *testing.T) {
	t.Setenv("PATH", binDir(t, map[string]string{"herdr": "exit 0"}))
	got := AgyChecks(projectWithProfiles(t, agyProfile), t.TempDir(), t.TempDir(), false, nil)
	if len(got) != 1 || got[0].Name != "Antigravity (agy)" || !got[0].Warn || got[0].Required {
		t.Fatalf("got %+v", got)
	}
	if !strings.Contains(got[0].Detail, "antigravity-cli") {
		t.Errorf("detail %q has no install hint", got[0].Detail)
	}
}

func TestAgyChecks_CommanderWithoutBinaryFailsRequired(t *testing.T) {
	t.Setenv("PATH", binDir(t, nil))
	got := AgyChecks(projectWithProfiles(t, ""), t.TempDir(), t.TempDir(), true, nil)
	if len(got) != 1 || got[0].OK || got[0].Warn || !got[0].Required {
		t.Fatalf("got %+v, want required missing check", got)
	}
}

func TestAgyChecks_PresentWithConsumerOAuthWarnsWithoutFailing(t *testing.T) {
	t.Setenv("PATH", binDir(t, map[string]string{
		"agy":   `echo 1.5.16`,
		"herdr": `echo "antigravity-cli: installed (v1) (/x/herdr-agent-state.sh)"`,
	}))
	t.Setenv("AGY_ADC_AUTH", "")
	t.Setenv("GEMINI_API_KEY", "")

	got := AgyChecks(projectWithProfiles(t, ""), t.TempDir(), t.TempDir(), false, nil)
	if names(got) != "Antigravity (agy), Antigravity version, herdr integration for agy, Antigravity auth" {
		t.Fatalf("got %s", names(got))
	}
	if !got[0].OK || !got[1].OK || !got[2].OK {
		t.Errorf("expected binary/version/integration ok, got %+v", got[:3])
	}
	auth := got[3]
	if !auth.Warn || auth.Required || !strings.Contains(strings.ToLower(auth.Detail), "consumer oauth") {
		t.Errorf("auth check = %+v, want non-blocking consumer OAuth warning", auth)
	}
}

func TestAgyChecks_AuthOKWithAPIKeyOrADC(t *testing.T) {
	t.Run("ADC", func(t *testing.T) {
		t.Setenv("PATH", binDir(t, map[string]string{"agy": `echo 1.5.16`}))
		t.Setenv("AGY_ADC_AUTH", "true")
		t.Setenv("GEMINI_API_KEY", "")
		got := AgyChecks(projectWithProfiles(t, ""), t.TempDir(), t.TempDir(), false, nil)
		auth := got[len(got)-1]
		if !auth.OK || auth.Warn {
			t.Errorf("auth check with ADC = %+v, want OK", auth)
		}
	})

	t.Run("Gemini API key", func(t *testing.T) {
		home := t.TempDir()
		cfgDir := filepath.Join(home, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "settings.json"), []byte(`{"modelProvider":"gemini"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir(t, map[string]string{"agy": `echo 1.5.16`}))
		t.Setenv("AGY_ADC_AUTH", "")
		t.Setenv("GEMINI_API_KEY", "test-key")
		got := AgyChecks(projectWithProfiles(t, ""), t.TempDir(), home, false, nil)
		auth := got[len(got)-1]
		if !auth.OK || auth.Warn {
			t.Errorf("auth check with GEMINI_API_KEY = %+v, want OK", auth)
		}
	})
}

func TestAgyChecks_IntegrationNotInstalledWarns(t *testing.T) {
	t.Setenv("PATH", binDir(t, map[string]string{
		"agy":   `echo 1.5.16`,
		"herdr": `echo "antigravity-cli: not installed (/x/herdr-agent-state.sh)"`,
	}))
	t.Setenv("AGY_ADC_AUTH", "true")
	got := AgyChecks(projectWithProfiles(t, ""), t.TempDir(), t.TempDir(), false, nil)
	if len(got) < 3 || !got[2].Warn || !strings.Contains(got[2].Detail, "herdr integration install antigravity-cli") {
		t.Fatalf("got %+v", got)
	}
}
