// Package config resolves where logs and the database live. Paths are never
// hardcoded with "~" — a literal tilde is not expanded by the Go runtime and
// would silently create a directory named "~" in the working dir.
package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/dkhor2003/tokensight/internal/budget"
	"github.com/dkhor2003/tokensight/internal/model"
)

// Env var overrides. Per-tool so a user can point at a copied or archived log
// tree without touching the others.
const (
	EnvClaudeCodeLogDir = "TOKENSIGHT_CLAUDE_CODE_LOG_DIR"
	EnvCodexLogDir      = "TOKENSIGHT_CODEX_LOG_DIR"
	EnvDBPath           = "TOKENSIGHT_DB"
)

// Budget overrides. Machine-wide, not per-tool or per-project: the number a
// person budgets against is their total spend, and
// tokensight_budget_utilization_ratio carries only a `period` label to match.
const (
	EnvDailyBudget  = "TOKENSIGHT_DAILY_BUDGET_USD"
	EnvWeeklyBudget = "TOKENSIGHT_WEEKLY_BUDGET_USD"
)

// Config holds resolved absolute paths.
type Config struct {
	LogDirs map[string]string // tool -> log dir
	DBPath  string

	// Budget is the spending guardrail. A zero Budget means no limit was
	// configured, and nothing budget-related is queried or exported.
	Budget budget.Budget
}

// Load resolves log directories, the database path and the budget, applying
// env overrides. It does not check that any path exists: a missing log dir is
// a normal state (the user may not have that tool installed) and is reported
// by the scan, not treated as a startup failure.
//
// A malformed budget IS a startup failure, unlike a missing path. Falling back
// to "no budget" would leave the guardrail disarmed while the user believed
// they had set one, and an unset budget exports no series at all — so the
// mistake would be invisible on the dashboard that exists to catch it.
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

	daily, err := budget.ParseUSD(os.Getenv(EnvDailyBudget))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvDailyBudget, err)
	}
	weekly, err := budget.ParseUSD(os.Getenv(EnvWeeklyBudget))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvWeeklyBudget, err)
	}
	cfg.Budget = budget.Budget{DailyUSD: daily, WeeklyUSD: weekly}

	return cfg, nil
}

// LogDir returns the resolved log directory for a tool.
func (c *Config) LogDir(tool string) string { return c.LogDirs[tool] }

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
