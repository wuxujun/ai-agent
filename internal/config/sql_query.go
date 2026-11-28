package config

import "fmt"

// SQLQueryConfig bounds work on untrusted SQLite databases. SQLite's hard heap
// limit is process-wide and can only be lowered by PRAGMA, so memory changes
// require restart. Zero values use bounded defaults for programmatic configs.
type SQLQueryConfig struct {
	MaxMemoryMiB   int `mapstructure:"max_memory_mib"`
	TimeoutSeconds int `mapstructure:"timeout_seconds"`
}

func (c SQLQueryConfig) Limits() (memoryBytes int, timeoutSeconds int, err error) {
	if c.MaxMemoryMiB < 0 || c.MaxMemoryMiB > 2047 || c.TimeoutSeconds < 0 || c.TimeoutSeconds > 3600 {
		return 0, 0, fmt.Errorf("tool.sql_query requires max_memory_mib in 0..2047 and timeout_seconds in 0..3600 (0 uses defaults)")
	}
	if c.MaxMemoryMiB == 0 {
		c.MaxMemoryMiB = 64
	}
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = 10
	}
	return c.MaxMemoryMiB << 20, c.TimeoutSeconds, nil
}
