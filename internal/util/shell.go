// Package util provides common utility functions used across the codebase.
package util

import (
	"path"
	"regexp"
	"strings"
)

// ShellQuote wraps a string in single quotes, escaping any existing single quotes.
// This is safe for use in shell commands where the string should be treated literally.
func ShellQuote(s string) string {
	// Replace ' with '\'' (end quote, escaped quote, start quote)
	escaped := strings.ReplaceAll(s, "'", "'\\''")
	return "'" + escaped + "'"
}

// ShellDoubleQuote wraps s in double quotes for a POSIX shell so the shell
// still expands $VAR, ${VAR}, and $(...) in it. Use it for values the user
// expects expanded, like PATH=$HOME/.local/bin:$PATH; use ShellQuote for
// anything that must stay literal.
//
// The escaping rule, outside command substitutions: " and ` are escaped, so
// they arrive literally. A backslash directly before $ is kept as the shell's
// escape, so \$ yields a literal dollar ("pa\$\$word" -> pa$$word). Every
// other backslash, trailing ones included, is escaped and arrives literally.
//
// A $(...) is a new command context: the surrounding double quotes don't
// apply inside it, so its text is copied through unchanged and runs as
// written, quotes, backslashes, and backticks included
// ($(echo "a:b" | tr ':' '\n') splits on the colon). An unclosed $( gets
// no such treatment and is escaped like the rest of the value.
func ShellDoubleQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			b.WriteByte('\\')
			if i+1 < len(s) && s[i+1] == '$' {
				b.WriteByte('$') // \$ stays an escaped dollar, never an opener
				i++
			} else {
				b.WriteByte('\\')
			}
		case '"', '`':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '$':
			if end, _ := MatchExpansion(s, i); end > 0 && s[i+1] == '(' {
				b.WriteString(s[i:end]) // a command substitution runs as written
				i = end - 1
			} else {
				b.WriteByte(c)
			}
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// MatchExpansion scans the ${...} or $(...) that opens at s[start] and
// returns the index just past its closing brace or paren. When it, or
// something nested in it, is never closed, end is -1 and unclosed is the
// innermost opener left open ("${" or "$("). For any other s[start], end is
// -1 and unclosed is "".
//
// It reads s the way the shell reads a value ShellDoubleQuote produced.
// Inside ${ }, only \$ is an escape and quotes are plain characters. Inside
// $( ), the text is shell code: a backslash escapes the next character,
// parentheses nest, single-quoted text is skipped, and a double-quoted
// string is its own context in which parentheses don't count but ${ and $(
// still open.
func MatchExpansion(s string, start int) (end int, unclosed string) {
	if start+1 >= len(s) || s[start] != '$' || (s[start+1] != '{' && s[start+1] != '(') {
		return -1, ""
	}
	// closers holds what closes each open context: '}' for ${, ')' for $(
	// and each paren nested in it, '"' for a double-quoted string in $( ).
	var closers []byte
	for i := start; i < len(s); i++ {
		c := s[i]
		var top byte
		if len(closers) > 0 {
			top = closers[len(closers)-1]
		}
		inCode := top == ')' || top == '"'
		switch {
		case c == '\\' && (inCode || (i+1 < len(s) && s[i+1] == '$')):
			i++
		case c == '$' && i+1 < len(s) && s[i+1] == '{':
			closers = append(closers, '}')
			i++
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			closers = append(closers, ')')
			i++
		case top == ')' && c == '(':
			closers = append(closers, ')')
		case top == ')' && c == '"':
			closers = append(closers, '"')
		case top == ')' && c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				i = len(s) // an unclosed quote swallows everything after it
				break
			}
			i += j + 1
		case c == top:
			closers = closers[:len(closers)-1]
			if len(closers) == 0 {
				return i + 1, ""
			}
		}
	}
	// A '"' only ever sits inside a $( ), so it reports as "$(".
	if closers[len(closers)-1] == '}' {
		return -1, "${"
	}
	return -1, "$("
}

// ShellQuoteJoin quotes each argument and joins them with single spaces.
func ShellQuoteJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = ShellQuote(a)
	}
	return strings.Join(quoted, " ")
}

// IsCompoundCommand reports whether cmd contains shell control operators or
// substitutions (pipes, ;, &, redirections, $(), backticks) outside single
// quotes. Appending arguments to a compound command is ambiguous: they would
// bind to the last command in the pipeline, not the intended one.
func IsCompoundCommand(cmd string) bool {
	inSingle := false
	inDouble := false
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case inSingle:
			if c == '\'' {
				inSingle = false
			}
		case c == '\\':
			i++ // skip escaped character
		case inDouble:
			switch c {
			case '"':
				inDouble = false
			case '`':
				return true // command substitution runs inside double quotes
			case '$':
				if i+1 < len(cmd) && cmd[i+1] == '(' {
					return true
				}
			}
		case c == '\'':
			inSingle = true
		case c == '"':
			inDouble = true
		case c == '|' || c == ';' || c == '&' || c == '<' || c == '>' || c == '`' || c == '\n':
			return true
		case c == '$':
			if i+1 < len(cmd) && cmd[i+1] == '(' {
				return true
			}
		}
	}
	return false
}

// pipefailPattern matches the command that turns pipefail on for what follows:
// "set -euo pipefail", or zsh's "setopt pipefail".
var pipefailPattern = regexp.MustCompile(`^[\s({]*(?:set\s(?:.*\s)?-\w*o|setopt)\s+pipe_?fail\b`)

// outputReaders are commands that only print or filter text. Test output they
// feed into a pipe is from an earlier run, so no runner's exit code is lost.
var outputReaders = map[string]bool{
	"awk": true, "cat": true, "curl": true, "echo": true, "gh": true, "git": true, "grep": true,
	"head": true, "jq": true, "less": true, "printf": true, "rg": true, "sed": true, "tail": true, "zcat": true,
}

// PipeHidesExitCode reports whether a command that failed in cmd can go
// unnoticed because its output is piped: without `set -o pipefail` the shell
// reports only the last stage's status. It's false when cmd drops a failure
// on purpose (`|| true`), and when all it pipes is text. A runner can be
// behind any other name ("make test"), so those count.
func PipeHidesExitCode(cmd string) bool {
	stages := splitShellList(cmd)
	for i, stage := range stages {
		if pipefailPattern.MatchString(stage.text) {
			return false
		}
		if stage.next != "|" || stage.onlyReads() {
			continue
		}
		dropped := false
		for j := i; stages[j].next != ";"; j++ {
			// Any other command after || waits for a failure that never comes.
			if then := strings.Fields(stages[j+1].text); stages[j].next == "||" && len(then) > 0 {
				name := strings.TrimRight(then[0], ")")
				dropped = dropped || name == "true" || name == ":"
			}
		}
		if !dropped {
			return true
		}
	}
	return false
}

// shellStage is one command of a shell list and the operator after it: "|",
// "||", "&&", or ";" for anything that starts a new list.
type shellStage struct {
	text string
	next string
}

// onlyReads reports whether the stage runs one of outputReaders.
func (s shellStage) onlyReads() bool {
	if strings.HasSuffix(strings.TrimSpace(s.text), ")") {
		return false // the end of a subshell, which can have run anything
	}
	for _, word := range strings.Fields(s.text) {
		if name, _, ok := strings.Cut(word, "="); ok && !strings.ContainsAny(name, "/'\"") {
			continue // an env var for the command
		}
		if word == "env" {
			continue
		}
		return outputReaders[path.Base(strings.Trim(word, `"'`))]
	}
	return false
}

// splitShellList splits cmd at the control operators outside quotes, comments
// and $(...).
func splitShellList(cmd string) []shellStage {
	var stages []shellStage
	start := 0
	var quote byte
	substitutions := 0 // open parentheses since a $(
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch {
		case quote == '\'':
			if c == quote {
				quote = 0
			}
		case c == '\\':
			i++ // skip escaped character
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '(' && (substitutions > 0 || (i > 0 && cmd[i-1] == '$')):
			substitutions++
		case c == ')' && substitutions > 0:
			substitutions--
		case substitutions > 0:
		case c == '#' && (i == 0 || strings.IndexByte(" \t\n;", cmd[i-1]) >= 0):
			for i+1 < len(cmd) && cmd[i+1] != '\n' {
				i++
			}
		default:
			if op, width := shellOperator(cmd, i); op != "" {
				stages = append(stages, shellStage{text: cmd[start:i], next: op})
				start = i + width
				i = start - 1
			}
		}
	}
	return append(stages, shellStage{text: cmd[start:], next: ";"})
}

// shellOperator returns the control operator at cmd[i] as shellStage.next has
// it, and its width. It's "" when there's none.
func shellOperator(cmd string, i int) (op string, width int) {
	var before, after byte
	if i > 0 {
		before = cmd[i-1]
	}
	if i+1 < len(cmd) {
		after = cmd[i+1]
	}
	switch c := cmd[i]; {
	case (c == '|' || c == '&') && after == c:
		return cmd[i : i+2], 2
	case c == '|' && before != '>': // `>|` overwrites a file
		return "|", 1
	case c == ';' || c == '\n':
		return ";", 1
	case c == '&' && before != '<' && before != '>' && before != '|' && after != '>': // `2>&1`, `|&`, `&>`
		return ";", 1
	}
	return "", 0
}

// ShellQuotePreserveTilde quotes a path for shell execution while preserving tilde expansion.
// For paths starting with ~/, the tilde is kept unquoted and the rest is single-quoted.
// For other paths, the entire path is single-quoted.
//
// This is useful for remote command construction where you want the remote shell
// to expand ~ to the user's home directory, but still handle paths with spaces safely.
func ShellQuotePreserveTilde(path string) string {
	if strings.HasPrefix(path, "~/") {
		// Keep ~ unquoted, quote the rest
		return "~/" + ShellQuote(path[2:])
	}
	if path == "~" {
		return "~"
	}
	return ShellQuote(path)
}
