package config

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestSQLQueryConfigReload(t *testing.T) {
	path, before := loadBrainReloadFixture(t)
	if before.Tool.SQLQuery.MaxMemoryMiB != 64 || before.Tool.SQLQuery.TimeoutSeconds != 10 {
		t.Fatal("incorrect SQL defaults")
	}
	write := func(extra string) {
		t.Helper()
		if err := os.WriteFile(path, append(brainReloadConfig("./data/brain"), []byte("\ntool:\n  sql_query:\n"+extra)...), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("    timeout_seconds: 1\n")
	if _, changes, err := Reload(); err != nil || !strings.Contains(strings.Join(changes, "\n"), "tool.sql_query.timeout_seconds") {
		t.Fatalf("valid reload: %v, %v", changes, err)
	}
	active, revision := Get(), Revision()
	for _, value := range []string{"    timeout_seconds: -1\n", "    max_memory_mib: -1\n", "    max_memory_mib: 2048\n"} {
		write(value)
		if _, _, err := Reload(); err == nil {
			t.Fatal("invalid config accepted")
		}
		if Get() != active || Revision() != revision {
			t.Fatal("rejected reload replaced snapshot")
		}
	}
	write("    max_memory_mib: 128\n")
	if _, _, err := Reload(); !errors.Is(err, ErrRestartRequired) {
		t.Fatalf("memory limit must require restart: %v", err)
	}
	if Get() != active || Revision() != revision {
		t.Fatal("restart-required reload replaced snapshot")
	}
}
