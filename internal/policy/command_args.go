package policy

import (
	"errors"
	"fmt"
	"strings"
)

var gitReadOnlySubcommands = map[string]bool{
	"status": true, "diff": true, "log": true, "show": true, "ls-files": true,
	"blame": true, "rev-parse": true, "grep": true, "shortlog": true, "describe": true,
}

// interpreterCommands can execute arbitrary code regardless of arguments and
// must always be routed through the high-risk approval path.
var interpreterCommands = map[string]bool{
	"bash": true, "sh": true, "python": true, "python3": true, "node": true,
}

// IsInterpreterCommand reports whether cmd is a general-purpose interpreter.
func IsInterpreterCommand(cmd string) bool { return interpreterCommands[cmd] }

// ValidateCommandArgs rejects arguments that themselves spawn programs or
// escape the workspace. Call it in addition to (it includes) ValidateCommand.
func ValidateCommandArgs(cmd string, args []string) error {
	if err := ValidateCommand(cmd); err != nil {
		return err
	}
	switch cmd {
	case "git":
		return validateGitArgs(args)
	case "find":
		for _, a := range optionArgs(args) {
			switch a {
			case "-exec", "-execdir", "-ok", "-okdir", "-delete", "-fprint", "-fprint0", "-fprintf", "-fls":
				return fmt.Errorf("find option %s is not allowed", a)
			}
		}
	case "rg":
		for _, a := range optionArgs(args) {
			if a == "--pre" || a == "--pre-glob" || strings.HasPrefix(a, "--pre=") || strings.HasPrefix(a, "--pre-glob=") {
				return errors.New("rg --pre/--pre-glob executes external programs and is not allowed")
			}
		}
	}
	return nil
}

// optionArgs returns the arguments before the first "--"; everything after it
// is a literal operand (search text, path) and must not be treated as a flag.
func optionArgs(args []string) []string {
	for i, a := range args {
		if a == "--" {
			return args[:i]
		}
	}
	return args
}

func validateGitArgs(args []string) error {
	if len(args) == 0 {
		return errors.New("git requires a subcommand")
	}
	if strings.HasPrefix(args[0], "-") {
		return errors.New("git global options are not allowed")
	}
	if !gitReadOnlySubcommands[args[0]] {
		return fmt.Errorf("git subcommand %q is not allowed", args[0])
	}
	for _, a := range optionArgs(args[1:]) {
		switch {
		case a == "--no-index":
			return errors.New("git --no-index is not allowed")
		case a == "--ext-diff", a == "--textconv",
			a == "--output", strings.HasPrefix(a, "--output="),
			strings.HasPrefix(a, "--upload-pack"), strings.HasPrefix(a, "--receive-pack"):
			return fmt.Errorf("git option %s is not allowed", a)
		}
	}
	return nil
}

// HardenedGitArgs prepends command-line config that overrides repository
// .git/config, neutralising hooks, fsmonitor, external diff and pagers.
func HardenedGitArgs(args []string) []string {
	out := []string{
		"--no-pager",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.pager=cat",
		"-c", "diff.external=",
		"-c", "protocol.allow=never",
	}
	if len(args) == 0 {
		return out
	}
	out = append(out, args[0])
	switch args[0] {
	case "diff", "log", "show":
		out = append(out, "--no-ext-diff", "--no-textconv")
	}
	return append(out, args[1:]...)
}

// GitEnv isolates git from system and global configuration.
func GitEnv() map[string]string {
	return map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_OPTIONAL_LOCKS":  "0",
	}
}
