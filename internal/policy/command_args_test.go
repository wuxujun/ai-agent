package policy

import "testing"

func TestDangerousArgsRejected(t *testing.T) {
	for _, c := range [][]string{
		{"rg", "--pre", "sh", "x"},
		{"rg", "--pre=sh", "x"},
		{"find", ".", "-exec", "sh", "-c", "id", ";"},
		{"find", ".", "-delete"},
		{"git", "-c", "core.sshCommand=sh", "status"},
		{"git", "diff", "--no-index", "/etc/passwd", "x"},
		{"git", "diff", "--ext-diff"},
		{"git", "push"},
		{"git"},
		{"curl", "http://example.com"},
	} {
		if err := ValidateCommandArgs(c[0], c[1:]); err == nil {
			t.Errorf("expected rejection: %v", c)
		}
	}
}

func TestSafeArgsAccepted(t *testing.T) {
	for _, c := range [][]string{
		{"rg", "-n", "TODO", "."},
		{"find", ".", "-name", "*.go"},
		{"git", "status"},
		{"git", "diff", "HEAD~1"},
	} {
		if err := ValidateCommandArgs(c[0], c[1:]); err != nil {
			t.Errorf("unexpected rejection %v: %v", c, err)
		}
	}
}

func TestHardenedGitArgs(t *testing.T) {
	got := HardenedGitArgs([]string{"diff", "HEAD"})
	want := map[string]bool{"core.hooksPath=/dev/null": false, "--no-ext-diff": false, "--no-textconv": false}
	for _, a := range got {
		if _, ok := want[a]; ok {
			want[a] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Errorf("missing %s in %v", k, got)
		}
	}
	if got[len(got)-1] != "HEAD" {
		t.Errorf("user args must come last: %v", got)
	}
}

func TestInterpreterClassification(t *testing.T) {
	for _, c := range []string{"bash", "sh", "python", "python3", "node"} {
		if !IsInterpreterCommand(c) {
			t.Errorf("%s must be classified as interpreter", c)
		}
	}
	if IsInterpreterCommand("rg") {
		t.Error("rg is not an interpreter")
	}
}

func TestLiteralOperandsAfterDoubleDash(t *testing.T) {
	for _, c := range [][]string{
		{"rg", "-n", "--", "--pre", "."},
		{"git", "diff", "--", "docs/--output.md"},
	} {
		if err := ValidateCommandArgs(c[0], c[1:]); err != nil {
			t.Errorf("operand after -- must be literal %v: %v", c, err)
		}
	}
}
