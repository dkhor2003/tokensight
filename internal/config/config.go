// Package config resolves where logs and the database live. Paths are never
// hardcoded with "~" — a literal tilde is not expanded by the Go runtime and
// would silently create a directory named "~" in the working dir.
package config

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/dkhor2003/tokensight/internal/model"
)

// Env var overrides. Per-tool so a user can point at a copied or archived log
// tree without touching the others.
const (
	EnvClaudeCodeLogDir = "TOKENSIGHT_CLAUDE_CODE_LOG_DIR"
	EnvCodexLogDir      = "TOKENSIGHT_CODEX_LOG_DIR"
	EnvDBPath           = "TOKENSIGHT_DB"
)

// Budget env vars. Dollars per period, e.g. "20" or "12.50".
//
// Env rather than a config file because a budget is two scalars, and rather
// than a column in SQLite because the database holds what the logs said, not
// what the user configured. (It is NOT disposable: Claude Code deletes old logs,
// so for older sessions the database is the only copy.)
const (
	EnvBudgetDailyUSD  = "TOKENSIGHT_BUDGET_DAILY_USD"
	EnvBudgetWeeklyUSD = "TOKENSIGHT_BUDGET_WEEKLY_USD"
)

// Budget is the configured spend ceiling for each period, in USD.
//
// Zero means no budget is set for that period, which is not the same as a
// budget of zero: tokensight_budget_utilization_ratio is not exported at all
// for an unset period. Dividing by a budget of $0 would give +Inf, and
// emitting 0 instead would assert the user is comfortably under a limit they
// never chose.
type Budget struct {
	DailyUSD  float64
	WeeklyUSD float64
}

// Validate rejects amounts that would silently disable the budget alert.
//
// NaN needs naming: strconv.ParseFloat accepts it, every comparison against it
// is false, so it passes a "< 0" check and then never fires an alert.
func (b Budget) Validate() error {
	for _, v := range []float64{b.DailyUSD, b.WeeklyUSD} {
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("budget %v is not a dollar amount of zero or more", v)
		}
	}
	return nil
}

// Config holds resolved absolute paths.
type Config struct {
	LogDirs map[string]string // tool -> log dir
	DBPath  string
	Budget  Budget
}

// Load resolves log directories and the database path, applying env
// overrides. It does not check that any of them exist: a missing log dir is a
// normal state (the user may not have that tool installed) and is reported by
// the scan, not treated as a startup failure.
func Load() (*Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home dir: %w", err)
	}

	cfg := &Config{
		LogDirs: map[string]string{
			model.ToolClaudeCode: envOr(EnvClaudeCodeLogDir, filepath.Join(home, ".claude", "projects")),
			model.ToolCodex:      envOr(EnvCodexLogDir, filepath.Join(home, ".codex", "sessions")),
		},
		DBPath: envOr(EnvDBPath, filepath.Join(home, ".local", "share", "tokensight", "tokensight.db")),
	}

	// A malformed budget is an error rather than a fallback to "unset". The
	// failure mode of the quiet version is the worst one available here: the
	// user believes they are being alerted, the series is silently absent, and
	// nothing ever fires.
	daily, err := budgetFromEnv(EnvBudgetDailyUSD)
	if err != nil {
		return nil, err
	}
	weekly, err := budgetFromEnv(EnvBudgetWeeklyUSD)
	if err != nil {
		return nil, err
	}
	cfg.Budget = Budget{DailyUSD: daily, WeeklyUSD: weekly}

	return cfg, nil
}

// budgetFromEnv parses a dollar amount, returning 0 when the var is unset.
func budgetFromEnv(key string) (float64, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: not a dollar amount: %w", key, raw, err)
	}
	if err := (Budget{DailyUSD: v}).Validate(); err != nil {
		return 0, fmt.Errorf("%s=%q: %w", key, raw, err)
	}
	return v, nil
}

// LogDir returns the resolved log directory for a tool.
func (c *Config) LogDir(tool string) string { return c.LogDirs[tool] }

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
