package tools

import (
	"context"
	"errors"
	"github.com/wuxujun/ai-agent/internal/config"
	"github.com/wuxujun/ai-agent/internal/policy/containersandbox"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunCommandRequiresIsolationBeforeHostExecution(t *testing.T) {
	if _, err := exec_LookPath("sh"); err != nil {
		t.Skip("sh is unavailable")
	}
	for _, mode := range []string{"", "local"} {
		t.Run(mode, func(t *testing.T) {
			work := t.TempDir()
			marker := filepath.Join(work, "executed")
			t.Cleanup(config.OverrideForTesting(func(c *config.Config) {
				c.Tool.Sandbox = containersandbox.Config{Mode: mode, RequireIsolation: true}
			}))
			out, err := RunCommand(t.Context(), work, "sh", "-c", `printf executed > "$1"`, "sh", marker)
			if err == nil || !strings.Contains(err.Error(), "require_isolation") || out != "" {
				t.Fatalf("host execution was not rejected: output=%q err=%v", out, err)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("command execution marker exists or cannot be checked: %v", err)
			}
		})
	}
}

func TestSandboxExitClassification(t *testing.T) {
	exit := &containersandbox.ExitError{Code: 1}
	if code, ok := commandExitCode(exit); !ok || code != 1 {
		t.Fatal("Docker command exit contract lost")
	}
	for _, err := range []error{errors.Join(exit, containersandbox.ErrCleanup), errors.Join(exit, context.Canceled), context.DeadlineExceeded, errors.New("daemon unavailable")} {
		if _, ok := commandExitCode(err); ok {
			t.Fatal("infrastructure failure treated as command exit")
		}
	}
}
func TestDockerDoesNotFallBackToHost(t *testing.T) {
	// A valid configuration with an unavailable daemon must not run the host
	// command. Use a workspace inside cwd so it reaches the socket preflight.
	t.Setenv("TMPDIR", ".")
	t.Setenv("TMP", ".")
	t.Setenv("TEMP", ".")
	work, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, err = filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.OverrideForTesting(func(c *config.Config) {
		c.Tool.Sandbox = containersandbox.Config{Mode: "docker", SocketPath: filepath.Join(work, "absent.sock"), Image: "sha256:" + strings.Repeat("a", 64), User: "65532:65532", CPUs: 1, MemoryMiB: 256, PidsLimit: 64, TmpfsMiB: 64}
	}))
	out, err := RunCommand(t.Context(), work, "sh", "-c", "printf host-command-ran")
	if err == nil || out != "" || !strings.Contains(err.Error(), "Unix socket") {
		t.Fatalf("Docker socket failure did not fail closed: %v", err)
	}
}
