// Package config resolves where logs and the database live. Paths are never
// hardcoded with "~" — a literal tilde is not expanded by the Go runtime and
// would silently create a directory named "~" in the working dir.
package config

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/dkhor2003/tokensight/internal/model"
)

// Env var overrides. Per-tool so a user can point at a copied or archived log
// tree without touching the others.
const (
	EnvClaudeCodeLogDir = "TOKENSIGHT_CLAUDE_CODE_LOG_DIR"
	EnvCodexLogDir      = "TOKENSIGHT_CODEX_LOG_DIR"
	EnvDBPath           = "TOKENSIGHT_DB"
)

// Config holds resolved absolute paths.
type Config struct {
	LogDirs map[string]string // tool -> log dir
	DBPath  string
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
