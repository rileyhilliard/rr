package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/output"
	"github.com/rileyhilliard/rr/internal/util"
)

const maxRerunFiles = 10

// rerunCommand offers a command only when every file resolves from the
// project root, where a named task runs. A runner can print a path relative
// to a different root, or a stack frame from outside the project.
func rerunCommand(name string, task *config.TaskConfig, command, root string, failures []output.TestFailure) string {
	if name == "" || strings.HasPrefix(name, "-") || task == nil || root == "" || len(failures) == 0 || !takesTestFiles(task, command) {
		return ""
	}
	// Bare local tasks start in the caller's directory. A command without
	// --local may start at the project root on a different host.
	if subdirOffset(root) != "" {
		return ""
	}
	var files []string
	for _, failure := range failures {
		file := failure.File
		if !filepath.IsLocal(file) || strings.ContainsAny(file, "\r\n\\:") {
			return ""
		}
		file = strings.TrimPrefix(file, "./")
		if file != filepath.Clean(file) || strings.HasPrefix(file, "-") {
			return ""
		}
		if slices.Contains(files, file) {
			continue
		}
		info, err := os.Stat(filepath.Join(root, file))
		if err != nil || !info.Mode().IsRegular() || len(files) == maxRerunFiles {
			return ""
		}
		files = append(files, file)
	}
	for i, file := range files {
		files[i] = shellArg(file)
	}
	command = "rr " + shellArg(name)
	if task.ShardWithArgs {
		command += " --shards 1" // Vitest fails when there are more shards than files
	}
	return command + " " + strings.Join(files, " ")
}

var simpleShellArg = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)

func shellArg(arg string) string {
	if simpleShellArg.MatchString(arg) {
		return arg
	}
	return util.ShellQuote(arg)
}

// Check both what ran and where a file would land on the next invocation.
// Steps and dependency plans don't forward task arguments.
func takesTestFiles(task *config.TaskConfig, command string) bool {
	if task.Run == "" || len(task.Steps) != 0 || config.HasDependencies(task) || util.IsCompoundCommand(command) {
		return false
	}
	args := commandWords(command)
	if len(args) == 0 {
		return false
	}
	for _, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--root", "--rootDir", "--rootdir", "--cwd", "--dir", "--config", "-c", "-C":
			return false
		}
	}
	const file = "rr-test-file"
	run, err := effectiveTaskCommand(task, []string{file})
	if err != nil || util.IsCompoundCommand(run) || strings.ContainsAny(run, "#\r\n") {
		return false
	}
	// A quoted or embedded placeholder can turn several files into one word.
	if !slices.Contains(strings.Fields(run), util.ShellQuote(file)) {
		return false
	}
	return fileRunner(commandWords(run), file)
}

func fileRunner(words []string, file string) bool {
	if len(words) == 0 {
		return false
	}
	switch words[0] {
	case "npx", "bunx", "pnpm", "yarn":
		words = words[1:]
	case "uv":
		if len(words) < 3 || words[1] != "run" || words[2] != "pytest" {
			return false
		}
		words = words[2:]
	case "python", "python3":
		if len(words) < 3 || words[1] != "-m" || words[2] != "pytest" {
			return false
		}
		words = words[2:]
	}
	if len(words) < 2 {
		return false
	}
	switch filepath.Base(words[0]) {
	case "vitest":
		words = words[1:]
		if words[0] == "run" {
			words = words[1:]
		}
	case "jest", "pytest", "py.test":
		words = words[1:]
	case "playwright", "bun":
		if words[1] != "test" {
			return false
		}
		words = words[2:]
	default:
		return false
	}
	return fileArguments(words, file)
}

// A fixed path would run alongside the failed files. Unknown options may
// consume the file as their value, or change the runner's working directory.
func fileArguments(words []string, file string) bool {
	found := false
	for _, word := range words {
		switch word {
		case file:
			if found {
				return false
			}
			found = true
		case "--run", "--ci", "--runInBand", "--passWithNoTests", "--silent", "--coverage", "-q", "-v", "-x", "--":
		default:
			if !strings.HasPrefix(word, "--reporter=") && word != "--shard=1/1" {
				return false
			}
		}
	}
	return found
}

// commandWords removes shell quoting without running substitutions or
// consulting the local environment for a command that ran on another host.
func commandWords(command string) []string {
	parsed, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(parsed.Stmts) != 1 {
		return nil
	}
	call, ok := parsed.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok {
		return nil
	}
	var words []string
	for _, arg := range call.Args {
		dynamic := false
		syntax.Walk(arg, func(node syntax.Node) bool {
			switch node.(type) {
			case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst, *syntax.ExtGlob:
				dynamic = true
			}
			return !dynamic
		})
		if dynamic {
			return nil
		}
		word, err := expand.Literal(&expand.Config{Env: expand.ListEnviron()}, arg)
		if err != nil {
			return nil
		}
		words = append(words, word)
	}
	return words
}
