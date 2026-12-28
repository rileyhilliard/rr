package hook

import (
	"fmt"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// This file finds the simple commands in a piece of shell source, and the
// directory each one runs in.

// localVar is the variable that lets a command run on this machine.
const localVar = "RR_LOCAL"

// command is one simple command.
type command struct {
	// dir is the absolute directory it runs in, or empty when that depends on
	// something only the shell knows.
	dir string
	// runners are the words of the programs in front of it, like npx, without
	// their options.
	runners []string
	// words are the program and its arguments.
	words []word
	// vars are the variables set for just this command.
	vars []string
}

// commandReader collects the commands of a shell source.
type commandReader struct {
	getenv   func(string) string
	commands []command
	err      error // the first source that couldn't be parsed
}

// read adds the commands in src, which runs with the state in sc.
func (r *commandReader) read(src string, sc *scope) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
	if err != nil {
		if r.err == nil {
			r.err = fmt.Errorf("can't parse the command: %w", err)
		}
		return
	}
	walk := sourceWalker{commandReader: r, words: wordReader{src: src, getenv: r.getenv}}
	walk.stmts(file.Stmts, sc)
}

// sourceWalker walks one parsed source in the order it runs.
type sourceWalker struct {
	*commandReader
	words wordReader
}

func (w *sourceWalker) stmts(stmts []*syntax.Stmt, sc *scope) {
	for _, stmt := range stmts {
		w.stmt(stmt, sc)
	}
}

func (w *sourceWalker) stmt(stmt *syntax.Stmt, sc *scope) {
	if stmt == nil {
		return
	}
	for _, redirect := range stmt.Redirs {
		// Only the target. A here-document's body is text for the command.
		if redirect.Word != nil {
			w.substitutions(redirect.Word, sc)
		}
	}
	if stmt.Background || stmt.Coprocess {
		sc = sc.subshell()
	}
	if stmt.Cmd != nil {
		w.cmd(stmt.Cmd, sc)
	}
}

func (w *sourceWalker) cmd(cmd syntax.Command, sc *scope) {
	switch c := cmd.(type) {
	case *syntax.CallExpr:
		w.call(c, sc)
	case *syntax.DeclClause:
		w.assigns(c.Assigns, sc)
		w.assigns(c.Args, sc)
	case *syntax.BinaryCmd:
		w.binary(c, sc)
	case *syntax.Subshell:
		w.stmts(c.Stmts, sc.subshell())
	case *syntax.Block:
		w.stmts(c.Stmts, sc)
	case *syntax.TimeClause:
		w.stmt(c.Stmt, sc)
	case *syntax.CoprocClause:
		w.stmt(c.Stmt, sc.subshell())
	case *syntax.FuncDecl:
		w.stmt(c.Body, sc.subshell())
	case *syntax.IfClause:
		w.ifClause(c, sc)
	case *syntax.WhileClause:
		w.stmts(c.Cond, sc)
		sc.oneOf(func(sc *scope) { w.stmts(c.Do, sc) })
	case *syntax.ForClause:
		w.substitutions(c.Loop, sc)
		sc.oneOf(func(sc *scope) { w.stmts(c.Do, sc) })
	case *syntax.CaseClause:
		w.substitutions(c.Word, sc)
		branches := make([]func(*scope), len(c.Items))
		for i, item := range c.Items {
			branches[i] = func(sc *scope) { w.stmts(item.Stmts, sc) }
		}
		sc.oneOf(branches...)
	default:
		// [[ ]], (( )) and let run nothing but the substitutions in them.
		w.substitutions(cmd, sc)
	}
}

func (w *sourceWalker) binary(c *syntax.BinaryCmd, sc *scope) {
	switch c.Op {
	case syntax.Pipe, syntax.PipeAll:
		w.stmt(c.X, sc.subshell())
		w.stmt(c.Y, sc.subshell())
	case syntax.OrStmt:
		w.stmt(c.X, sc)
		sc.oneOf(func(sc *scope) { w.stmt(c.Y, sc) })
	default:
		w.stmt(c.X, sc)
		w.stmt(c.Y, sc)
	}
}

func (w *sourceWalker) ifClause(c *syntax.IfClause, sc *scope) {
	w.stmts(c.Cond, sc)
	branches := []func(*scope){func(sc *scope) { w.stmts(c.Then, sc) }}
	if c.Else != nil {
		branches = append(branches, func(sc *scope) { w.ifClause(c.Else, sc) })
	}
	sc.oneOf(branches...)
}

// substitutions walks the commands in every $( ) and <( ) under node.
func (w *sourceWalker) substitutions(node syntax.Node, sc *scope) {
	syntax.Walk(node, func(n syntax.Node) bool {
		switch sub := n.(type) {
		case *syntax.CmdSubst:
			w.stmts(sub.Stmts, sc.subshell())
			return false
		case *syntax.ProcSubst:
			w.stmts(sub.Stmts, sc.subshell())
			return false
		}
		return true
	})
}

// assigns reads variable assignments and returns their names. RR_LOCAL counts
// for everything after it, not only the command it's in front of: someone who
// writes 'RR_LOCAL=1 cd web && vitest' means the whole line.
func (w *sourceWalker) assigns(assigns []*syntax.Assign, sc *scope) []string {
	var names []string
	for _, assign := range assigns {
		w.substitutions(assign, sc)
		if assign.Name == nil {
			continue
		}
		if assign.Name.Value != localVar {
			names = append(names, assign.Name.Value)
			continue
		}
		if value := assign.Value; value != nil {
			text, known := w.words.literal(value)
			sc.local = !known || isOn(text)
		}
	}
	return names
}

// isOn reports whether an on/off variable's value means on.
func isOn(value string) bool {
	return value != "" && value != "0" && value != "false"
}

func (w *sourceWalker) call(c *syntax.CallExpr, sc *scope) {
	vars := w.assigns(c.Assigns, sc)
	typed := make([]word, len(c.Args))
	for i, arg := range c.Args {
		w.substitutions(arg, sc)
		typed[i] = w.words.word(arg)
	}
	run := unwrap(typed)
	if value, set := run.env[localVar]; set && isOn(value) {
		sc.local = true
	}
	if len(run.words) == 0 || !run.judged {
		return
	}
	program := run.words[0].program()
	switch {
	case program == "cd" || program == "pushd":
		sc.dir = changedDir(sc.dir, w.getenv("HOME"), run.words[1:])
		return
	case program == "popd":
		sc.dir = ""
		return
	case slices.Contains(shells, program):
		if i := scriptArg(run.words); i > 0 {
			script := c.Args[len(c.Args)-len(run.words)+i]
			w.read(w.words.script(script), sc.subshell())
			return
		}
	}
	if sc.local {
		return
	}
	for name := range run.env {
		vars = append(vars, name)
	}
	slices.Sort(vars)
	w.commands = append(w.commands, command{dir: sc.dir, runners: run.runners, words: run.words, vars: vars})
}
