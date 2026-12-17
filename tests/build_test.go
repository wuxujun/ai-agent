package tests

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildScriptOutput(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("build.sh requires bash")
	}
	for _, tc := range []struct {
		name        string
		existing    string
		platform    string
		unversioned bool
		wantErr     string
	}{
		{name: "new output"},
		{name: "existing output", existing: "."},
		{name: "other version", existing: "ai-agent-1.0.1-linux-amd64.tar.gz"},
		{name: "stable asset name", unversioned: true},
		{name: "version directory", existing: "ai-agent-1.0.2-linux-amd64/", wantErr: "版本包"},
		{name: "linux archive", existing: "ai-agent-1.0.2-linux-amd64.tar.gz", wantErr: "版本包"},
		{name: "checksum", existing: "ai-agent-1.0.2-linux-amd64.tar.gz.sha256", wantErr: "版本包"},
		{name: "windows archive", existing: "ai-agent-1.0.2-windows-amd64.zip", platform: "windows/amd64", wantErr: "版本包"},
		{name: "later platform conflict", existing: "ai-agent-1.0.2-windows-amd64.zip", platform: "linux/amd64,windows/amd64", wantErr: "版本包"},
		{name: "dangling archive symlink", existing: "symlink", wantErr: "版本包"},
		{name: "output file", existing: "file", wantErr: "不是目录"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(path, contents string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(path, []byte(contents), mode); err != nil {
					t.Fatal(err)
				}
			}
			mkdir := func(path string) {
				t.Helper()
				if err := os.MkdirAll(path, 0755); err != nil {
					t.Fatal(err)
				}
			}
			script, err := os.ReadFile("../build.sh")
			if err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(root, "build.sh"), string(script), 0755)
			for _, asset := range []string{
				"config.yaml", "teams.yaml", "docs/release-install-zh.md",
				"deploy/systemd/ai-agent.env.example", "deploy/systemd/ai-agent.service",
				"deploy/systemd/config.single-node.example.yaml",
				"deploy/security/config.production.example.yaml",
				"skills/code-review/SKILL.md", "skills/local-rag-file-search/SKILL.md",
				"skills/code-review/.env", ".env", "data/agent.db",
			} {
				path := filepath.Join(root, asset)
				mkdir(filepath.Dir(path))
				write(path, "fixture", 0644)
			}
			bin := filepath.Join(root, "bin")
			mkdir(bin)
			// Fake only compilation; exercise the real script and tar packaging.
			write(filepath.Join(bin, "go"), `#!/usr/bin/env bash
set -eu
if [[ "$*" == "tool dist list" ]]; then
  printf 'linux/amd64\nwindows/amd64\n'
  exit 0
fi
if [[ "$*" == "env GOVERSION" ]]; then
  printf 'go1.26.11\n'
  exit 0
fi
touch "$BUILD_TEST_MARKER"
while [[ $# -gt 0 ]]; do
  if [[ "$1" == "-o" ]]; then
    printf 'binary fixture' > "$2"
    exit 0
  fi
  shift
done
exit 1
`, 0755)
			output := filepath.Join(root, "dist", "linux")
			if tc.existing == "file" {
				mkdir(filepath.Dir(output))
				write(output, "preserve", 0644)
			} else if tc.existing != "" {
				mkdir(output)
				switch {
				case tc.existing == ".":
				case tc.existing == "symlink":
					err := os.Symlink("missing", filepath.Join(output, "ai-agent-1.0.2-linux-amd64.tar.gz"))
					if err != nil {
						t.Fatal(err)
					}
				case strings.HasSuffix(tc.existing, "/"):
					mkdir(filepath.Join(output, tc.existing))
				default:
					write(filepath.Join(output, tc.existing), "preserve", 0644)
				}
			}
			platform := tc.platform
			if platform == "" {
				platform = "linux/amd64"
			}
			marker := filepath.Join(root, "compiled")
			args := []string{"build.sh", platform, "-v", "1.0.2", "-o", "dist/linux"}
			packageName := "ai-agent-1.0.2-linux-amd64"
			if tc.unversioned {
				args = append(args, "--unversioned")
				packageName = "ai-agent-linux-amd64"
			}
			cmd := exec.Command("bash", args...)
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "BUILD_TEST_MARKER="+marker)
			got, err := cmd.CombinedOutput()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(string(got), tc.wantErr) {
					t.Fatalf("error = %v, output = %s; want %q", err, got, tc.wantErr)
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatal("conflicting output must be rejected before compilation")
				}
				if tc.existing != "file" {
					entries, err := os.ReadDir(output)
					if err != nil || len(entries) != 1 {
						t.Fatalf("conflict changed output directory: %v, %v", entries, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("build failed: %v\n%s", err, got)
			}
			archive := filepath.Join(output, packageName+".tar.gz")
			contents, err := os.ReadFile(archive)
			if err != nil || len(contents) == 0 {
				t.Fatalf("missing or empty archive: %v", err)
			}
			checksum, err := os.ReadFile(archive + ".sha256")
			if want := fmt.Sprintf("%x  %s\n", sha256.Sum256(contents), filepath.Base(archive)); err != nil || string(checksum) != want {
				t.Fatalf("checksum = %q, %v; want %q", checksum, err, want)
			}
			entries, err := exec.Command("tar", "-tzf", archive).Output()
			if err != nil {
				t.Fatal(err)
			}
			packaged := "\n" + string(entries)
			for _, asset := range []string{"server", "ai-agent.service", "ai-agent.env.example", "release-install-zh.md", "config.production.example.yaml", "skills/code-review/SKILL.md"} {
				if !strings.Contains(packaged, "\n"+packageName+"/"+asset+"\n") {
					t.Errorf("archive is missing %s", asset)
				}
			}
			for _, localFile := range []string{".env", "skills/code-review/.env", "data/agent.db"} {
				if strings.Contains(packaged, "\n"+packageName+"/"+localFile+"\n") {
					t.Errorf("archive contains local file %s", localFile)
				}
			}
			manifest, err := os.ReadFile(filepath.Join(output, packageName, "build-provenance.json"))
			if err != nil {
				t.Fatal(err)
			}
			var provenance struct {
				Version  string `json:"version"`
				Platform string `json:"platform"`
			}
			if err := json.Unmarshal(manifest, &provenance); err != nil || provenance.Version != "1.0.2" || provenance.Platform != platform {
				t.Fatalf("unexpected provenance %s: %v", manifest, err)
			}
			if tc.existing != "" && tc.existing != "." {
				contents, err := os.ReadFile(filepath.Join(output, tc.existing))
				if err != nil || string(contents) != "preserve" {
					t.Fatalf("existing package changed: %q, %v", contents, err)
				}
			}
		})
	}
}
