package doctorcheck

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/isaias-alt/vexillum/internal/cmdname"
	"github.com/isaias-alt/vexillum/internal/commanderreg"
	"github.com/isaias-alt/vexillum/internal/herdr"
	"github.com/isaias-alt/vexillum/internal/install"
	"github.com/isaias-alt/vexillum/internal/models"
	"github.com/isaias-alt/vexillum/internal/project"
	"github.com/isaias-alt/vexillum/internal/soldier"
)

// AgySupportedVersionPrefix is the Antigravity CLI version series vexillum's
// agy harness was verified against (agy 1.5.16).
const AgySupportedVersionPrefix = "1."

// AgyChecks reports on Antigravity CLI (`agy`), the harness a model profile can
// select with "harness": "agy": binary presence, version, herdr integration
// (`antigravity-cli`), and a non-blocking auth posture check. Nothing is
// reported unless a profile uses agy, agy is on PATH, or agy is a configured
// commander.
func AgyChecks(projectDir, vexillumHome, homeDir string, commander bool, probes *Probes) []Result {
	usesAgy := false
	if t, err := models.Load(projectDir, vexillumHome); err == nil {
		for _, p := range t.Profiles {
			if p.Harness == soldier.HarnessAgy {
				usesAgy = true
			}
		}
	}
	_, lookErr := exec.LookPath("agy")
	present := lookErr == nil
	if !usesAgy && !present && !commander {
		return nil
	}

	if !present && commander {
		return []Result{{Name: "Antigravity (agy)", Required: true, Detail: "agy not found in PATH - " + installHints["agy"]}}
	}
	if !present {
		return []Result{{Name: "Antigravity (agy)", Warn: true, Detail: "a model profile uses harness agy but agy is not on PATH - " + installHints["agy"]}}
	}
	out := []Result{{Name: "Antigravity (agy)", OK: true, Required: commander}, agyVersion()}
	if integration, ok := agyIntegration(probes); ok {
		out = append(out, integration)
	}
	out = append(out, agyAuthPosture(homeDir, os.Getenv))
	return out
}

func agyVersion() Result {
	const name = "Antigravity version"
	raw, err := exec.Command("agy", "--version").Output()
	if err != nil {
		return Result{Name: name, Warn: true, Detail: "could not determine agy version: " + err.Error()}
	}
	version := strings.TrimSpace(string(raw))
	if version == "" {
		return Result{Name: name, Warn: true, Detail: "agy --version printed nothing"}
	}
	if !strings.HasPrefix(version, AgySupportedVersionPrefix) {
		return Result{Name: name, Warn: true, Detail: fmt.Sprintf("%s is not a %s version - vexillum's agy harness was verified against %sx, this version may behave differently", version, AgySupportedVersionPrefix, AgySupportedVersionPrefix)}
	}
	return Result{Name: name, OK: true, Detail: version}
}

func agyIntegration(probes *Probes) (Result, bool) {
	if herdr.UsingHC() {
		return Result{}, false
	}
	if _, err := exec.LookPath("herdr"); err != nil {
		return Result{}, false
	}
	const name = "herdr integration for agy"
	state, detail, err := probes.IntegrationStatus("antigravity-cli")
	if err != nil {
		return Result{Name: name, Warn: true, Detail: "could not read the integration status: " + err.Error()}, true
	}
	switch state {
	case herdr.IntegrationNotInstalled:
		return Result{Name: name, Warn: true, Detail: "not installed, so herdr reads an agy soldier's state off the screen; run 'herdr integration install antigravity-cli'"}, true
	case herdr.IntegrationOutdated:
		return Result{Name: name, Warn: true, Detail: detail + "; run 'herdr integration install antigravity-cli' to update it"}, true
	}
	return Result{Name: name, OK: true, Detail: detail}, true
}

// agyAuthPosture warns (never fails) when agy appears to rely on consumer
// Google OAuth rather than GEMINI_API_KEY (with modelProvider=gemini) or GCP
// ADC (AGY_ADC_AUTH=true).
func agyAuthPosture(homeDir string, getenv func(string) string) Result {
	const name = "Antigravity auth"
	if strings.EqualFold(strings.TrimSpace(getenv("AGY_ADC_AUTH")), "true") {
		return Result{Name: name, OK: true, Detail: "GCP ADC (AGY_ADC_AUTH=true)"}
	}
	if strings.TrimSpace(getenv("GEMINI_API_KEY")) != "" && agyModelProvider(homeDir) == "gemini" {
		return Result{Name: name, OK: true, Detail: "Gemini API key (modelProvider=gemini, GEMINI_API_KEY set)"}
	}
	return Result{
		Name: name,
		Warn: true,
		Detail: "using consumer OAuth (no GEMINI_API_KEY with modelProvider=gemini, and AGY_ADC_AUTH is not set) - " +
			"Google states third-party orchestration on a consumer login is unsupported and may risk account suspension; consider GEMINI_API_KEY or GCP ADC",
	}
}

func agyModelProvider(homeDir string) string {
	if homeDir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(homeDir, ".gemini", "antigravity-cli", "settings.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		ModelProvider string `json:"modelProvider"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cfg.ModelProvider))
}

// AgyCommanderChecks reports on what an Antigravity commander needs beyond the
// binary: a live registered pane in commanders.json so the sentinel can push
// wakes through herdr when idle, and a vexillum block in AGENTS.md.
func AgyCommanderChecks(projectDir, vexillumHome string, probes *Probes) []Result {
	if _, err := exec.LookPath("agy"); err != nil {
		return nil
	}
	return agyCommanderChecks(projectDir, vexillumHome, herdr.Default(), probes)
}

func agyCommanderChecks(projectDir, vexillumHome string, h herdr.Locator, probes *Probes) []Result {
	out := []Result{agyCommanderRegistry(projectDir, vexillumHome, h, probes)}
	if block, ok := agyBlockVisible(projectDir); ok {
		out = append(out, block)
	}
	return out
}

func agyCommanderRegistry(projectDir, vexillumHome string, h herdr.Locator, probes *Probes) Result {
	const name = "Antigravity commander registered"
	root, err := project.Root(vexillumHome, projectDir)
	if err != nil {
		return Result{Name: name, Warn: true, Detail: err.Error()}
	}
	entries, err := commanderreg.Load(root)
	if err != nil {
		return Result{Name: name, Warn: true, Detail: err.Error()}
	}
	if _, ok := entries[soldier.HarnessAgy]; !ok {
		return Result{Name: name, Detail: "no agy commander has registered in this project yet; it does so the first time it runs '" + cmdname.Name +
			" dispatch' or '" + cmdname.Name + " forum open' here, and until then the sentinel cannot wake it"}
	}
	live, err := probes.resolveCommanders(root, vexillumHome, h)
	for _, c := range live {
		if c.Harness != soldier.HarnessAgy {
			continue
		}
		detail := "pane " + c.PaneID
		if c.Recomputed {
			detail += " (found again by directory, herdr gave the registered pane's id to something else)"
		}
		return Result{Name: name, OK: true, Detail: detail}
	}
	detail := "registered, but its pane no longer runs agy in this project; run '" + cmdname.Name + " dispatch' or '" + cmdname.Name + " forum open' from the open agy commander to register it again"
	if err != nil {
		detail += " (herdr: " + err.Error() + ")"
	}
	return Result{Name: name, Warn: true, Detail: detail}
}

func agyBlockVisible(projectDir string) (Result, bool) {
	const name = "Antigravity reads the vexillum block"
	shadowed, file, err := install.BlockShadowedByAgents(projectDir)
	switch {
	case err != nil:
		return Result{Name: name, Warn: true, Detail: err.Error()}, true
	case file == "":
		return Result{}, false
	case shadowed || file == install.ClaudeFile:
		return Result{Name: name, Warn: true, Detail: "the block is in " + install.ClaudeFile + ", but agy reads " + install.AgentsFile +
			"; delete the block from " + install.ClaudeFile + " and run '" + cmdname.Name + " init' to put it in " + install.AgentsFile}, true
	}
	return Result{Name: name, OK: true, Detail: install.AgentsFile + " holds it"}, true
}
