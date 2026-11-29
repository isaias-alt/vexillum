// Package health persists per-project harness and model cooldowns so vexillum
// can deterministically skip a harness/model that recently hit quota
// exhaustion, an unpaid subscription, auth failure, or rate limiting.
//
// State lives at <project root>/harness-health.json, written atomically under
// an advisory flock (harness-health.lock) so concurrent dispatch commands and
// the sentinel polling goroutine never clobber each other's updates.
package health

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/isaias-alt/vexillum/internal/atomicfile"
	"github.com/isaias-alt/vexillum/internal/state"
)

const (
	fileName = "harness-health.json"
	lockName = "harness-health.lock"

	// Default cooldown windows when a failure message carries no explicit reset
	// timestamp.
	DefaultRateLimitCooldown   = 2 * time.Minute
	DefaultOutageCooldown      = 2 * time.Minute
	DefaultStartupCooldown     = 15 * time.Minute
	DefaultQuotaCooldown       = 30 * time.Minute
	DefaultAuthCooldown        = 1 * time.Hour
	DefaultUnpaidSubCooldown   = 6 * time.Hour

	// MaxResetCooldown caps parsed ResetAt timestamps so a malformed or distant
	// reset banner can never lock out a harness indefinitely.
	MaxResetCooldown = 7 * 24 * time.Hour
)

// Entry records one active or historical cooldown for a harness or harness/model.
type Entry struct {
	Key        string             `json:"key"`
	Harness    string             `json:"harness"`
	Model      string             `json:"model,omitempty"`
	Class      state.FailureClass `json:"class"`
	Summary    string             `json:"summary,omitempty"`
	RecordedAt time.Time          `json:"recorded_at"`
	Until      time.Time          `json:"until"`
}

type store struct {
	SchemaVersion int              `json:"schema_version"`
	Entries       map[string]Entry `json:"entries"`
}

// Path returns <projectRoot>/harness-health.json.
func Path(projectRoot string) string {
	return filepath.Join(projectRoot, fileName)
}

func normalizeHarness(h string) string {
	if h == "" {
		return "claude"
	}
	return h
}

func harnessKey(harness string) string {
	return normalizeHarness(harness)
}

func modelKey(harness, model string) string {
	h := normalizeHarness(harness)
	if model == "" {
		return h
	}
	return h + "/" + model
}

// CooldownDuration returns the default cooldown for class when no ResetAt is
// known.
func CooldownDuration(class state.FailureClass) time.Duration {
	switch class {
	case state.FailureRateLimited:
		return DefaultRateLimitCooldown
	case state.FailureProviderOutage:
		return DefaultOutageCooldown
	case state.FailureStartupFailed:
		return DefaultStartupCooldown
	case state.FailureQuotaExhausted:
		return DefaultQuotaCooldown
	case state.FailureAuthFailed:
		return DefaultAuthCooldown
	case state.FailureUnpaidSubscription:
		return DefaultUnpaidSubCooldown
	default:
		return DefaultRateLimitCooldown
	}
}

// isHarnessWide reports whether class disables the whole harness (every model)
// rather than just the specific harness/model pair.
func isHarnessWide(class state.FailureClass) bool {
	return class == state.FailureAuthFailed || class == state.FailureUnpaidSubscription
}

// RecordFailure records a cooldown entry derived from failure f. Auth and
// unpaid-subscription failures apply harness-wide; quota, rate-limit, startup,
// and outage failures apply to harness/model (or harness when model is empty).
func RecordFailure(projectRoot string, f *state.TaskFailure, now time.Time) error {
	if f == nil || f.Class == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	until := f.ResetAt.UTC()
	if until.IsZero() || !until.After(now) {
		until = now.Add(CooldownDuration(f.Class))
	} else if maxUntil := now.Add(MaxResetCooldown); until.After(maxUntil) {
		until = maxUntil
	}

	h := normalizeHarness(f.Harness)
	var key, model string
	if isHarnessWide(f.Class) || f.Model == "" {
		key = harnessKey(h)
	} else {
		key = modelKey(h, f.Model)
		model = f.Model
	}

	return withLock(projectRoot, func() error {
		s, err := loadUnlocked(projectRoot)
		if err != nil {
			return err
		}
		pruneExpired(s, now)
		if existing, ok := s.Entries[key]; ok && existing.Until.After(until) {
			until = existing.Until
		}
		s.Entries[key] = Entry{
			Key:        key,
			Harness:    h,
			Model:      model,
			Class:      f.Class,
			Summary:    f.Summary,
			RecordedAt: now,
			Until:      until,
		}
		return saveUnlocked(projectRoot, s)
	})
}

// ActiveCooldown reports whether harness/model is currently cooled down at now,
// checking both harness-wide (auth/subscription) and model-specific entries.
func ActiveCooldown(projectRoot, harness, model string, now time.Time) (Entry, bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s, err := loadUnlocked(projectRoot)
	if err != nil {
		return Entry{}, false, err
	}
	h := normalizeHarness(harness)
	for _, key := range []string{harnessKey(h), modelKey(h, model)} {
		if e, ok := s.Entries[key]; ok && now.Before(e.Until) {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

// List returns all non-expired cooldown entries at now, sorted by Key.
func List(projectRoot string, now time.Time) ([]Entry, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s, err := loadUnlocked(projectRoot)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range s.Entries {
		if now.Before(e.Until) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Clear removes cooldown entries for harness (both harness-wide and per-model),
// or all entries when harness is empty.
func Clear(projectRoot, harness string) error {
	return withLock(projectRoot, func() error {
		s, err := loadUnlocked(projectRoot)
		if err != nil {
			return err
		}
		if harness == "" {
			s.Entries = map[string]Entry{}
		} else {
			h := normalizeHarness(harness)
			for k, e := range s.Entries {
				if e.Harness == h || k == h || strings.HasPrefix(k, h+"/") {
					delete(s.Entries, k)
				}
			}
		}
		return saveUnlocked(projectRoot, s)
	})
}

func pruneExpired(s *store, now time.Time) {
	for k, e := range s.Entries {
		if !now.Before(e.Until) {
			delete(s.Entries, k)
		}
	}
}

func loadUnlocked(projectRoot string) (*store, error) {
	raw, err := os.ReadFile(Path(projectRoot))
	if errors.Is(err, fs.ErrNotExist) {
		return &store{SchemaVersion: 1, Entries: map[string]Entry{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", fileName, err)
	}
	var s store
	if err := json.Unmarshal(raw, &s); err != nil {
		// A corrupted health cache must never block dispatch; start fresh.
		return &store{SchemaVersion: 1, Entries: map[string]Entry{}}, nil
	}
	if s.Entries == nil {
		s.Entries = map[string]Entry{}
	}
	return &s, nil
}

func saveUnlocked(projectRoot string, s *store) error {
	s.SchemaVersion = 1
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		return err
	}
	return atomicfile.WriteJSON(Path(projectRoot), s)
}

func withLock(projectRoot string, fn func() error) error {
	if err := os.MkdirAll(projectRoot, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(projectRoot, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}
