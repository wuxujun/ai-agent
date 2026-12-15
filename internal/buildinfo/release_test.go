package buildinfo

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// Execute the workflow's packaging step with the real shell packager and a stub Go compiler.
func TestReleaseArchivesFromCleanDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("release workflow runs on Ubuntu and requires Unix archive tools")
	}
	for _, tool := range []string{"bash", "tar", "zip"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("release regression requires %s: %v", tool, err)
		}
	}
	data, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []struct {
						OS        string `yaml:"os"`
						Arch      string `yaml:"arch"`
						AssetName string `yaml:"asset_name"`
					} `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
			Steps []struct{ Name, Run string } `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs["build-release"]
	var script string
	for _, step := range job.Steps {
		if step.Name == "Build and verify release archive" {
			script = step.Run
		}
	}
	if script == "" || len(job.Strategy.Matrix.Include) == 0 {
		t.Fatal("release archive step or platform matrix is missing")
	}
	packager, err := os.ReadFile("../../build.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, platform := range job.Strategy.Matrix.Include {
		t.Run(platform.OS+"/"+platform.Arch, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, content string, mode os.FileMode) {
				t.Helper()
				path := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			sources := map[string]string{
				"config.yaml":                                    "config.yaml",
				"teams.yaml":                                     "teams.yaml",
				"docs/release-install-zh.md":                     "release-install-zh.md",
				"deploy/systemd/ai-agent.env.example":            "ai-agent.env.example",
				"deploy/systemd/config.single-node.example.yaml": "config.single-node.example.yaml",
				"deploy/security/config.production.example.yaml": "config.production.example.yaml",
				"skills/code-review/SKILL.md":                    "skills/code-review/SKILL.md",
				"skills/local-rag-file-search/SKILL.md":          "skills/local-rag-file-search/SKILL.md",
			}
			for source := range sources {
				write(source, source, 0644)
			}
			const unit = "ai-agent.service"
			unitSource := "deploy/systemd/" + unit
			write(unitSource, unitSource, 0644)
			write("build.sh", string(packager), 0755)
			write(".git/fixture", "", 0644)
			write("bin/git", `#!/usr/bin/env bash
case "$1" in
  rev-parse) echo fixture-sha ;;
  status) exit 0 ;;
  show-ref) exit 1 ;;
  *) exit 2 ;;
esac
`, 0755)
			write("bin/go", `#!/usr/bin/env bash
case "$*" in
  "tool dist list") echo "$PLATFORM"; exit ;;
  "env GOVERSION") echo go1.26.11; exit ;;
esac
while [[ $# -gt 1 ]]; do
  if [[ "$1" == -o ]]; then
    printf 'fixture binary' > "$2"
    exit
  fi
  shift
done
exit 1
`, 0755)
			if _, err := exec.LookPath("sha256sum"); err != nil {
				write("bin/sha256sum", "#!/usr/bin/env bash\nexec shasum -a 256 \"$@\"\n", 0755)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "bash", "-e", "-o", "pipefail", "-c", script)
			cmd.Dir = root
			cmd.Env = append(os.Environ(),
				"PATH="+filepath.Join(root, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
				"APP_VERSION=v1.2.3-rc.1", "GITHUB_SHA=fixture-sha",
				"GITHUB_REF=refs/tags/v1.2.3-rc.1", "GITHUB_REPOSITORY=test/agent",
				"GITHUB_RUN_ID=123", "PLATFORM="+platform.OS+"/"+platform.Arch,
				"ASSET_NAME="+platform.AssetName,
			)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("archive failed: %v\n%s", err, output)
			}
			contents := readReleaseArchive(t, filepath.Join(root, "dist", platform.AssetName))
			prefix := "ai-agent-" + platform.OS + "-" + platform.Arch + "/"
			for source, path := range sources {
				if got := contents[prefix+path]; got != source {
					t.Errorf("archive entry %s = %q, want %q", path, got, source)
				}
			}
			binary := "server"
			if platform.OS == "windows" {
				binary += ".exe"
			}
			if contents[prefix+binary] != "fixture binary" {
				t.Error("archive is missing the expected executable")
			}
			if _, hasUnit := contents[prefix+unit]; hasUnit != (platform.OS == "linux") {
				t.Error("the systemd unit must only appear in Linux archives")
			}
			var provenance struct {
				Commit  string `json:"commit"`
				Dirty   bool   `json:"git_dirty"`
				RunID   string `json:"run_id"`
				Version string `json:"version"`
			}
			if err := json.Unmarshal([]byte(contents[prefix+"build-provenance.json"]), &provenance); err != nil ||
				provenance.Commit != "fixture-sha" || provenance.Dirty || provenance.RunID != "123" || provenance.Version != "v1.2.3-rc.1" {
				t.Errorf("unexpected provenance %+v: %v", provenance, err)
			}
			for _, name := range []string{"data", "logs", "workspace"} {
				if _, ok := contents[prefix+name+"/"]; !ok {
					t.Errorf("archive directory %s is missing", name)
				}
			}
		})
	}
}

func readReleaseArchive(t *testing.T, path string) map[string]string {
	t.Helper()
	contents := make(map[string]string)
	read := func(name string, reader io.Reader) {
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		contents[name] = string(data)
	}
	if strings.HasSuffix(path, ".zip") {
		archive, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer archive.Close()
		for _, file := range archive.File {
			reader, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			read(file.Name, reader)
			reader.Close()
		}
		return contents
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	archive := tar.NewReader(gz)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		read(header.Name, archive)
	}
	return contents
}
