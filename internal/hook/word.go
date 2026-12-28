package hook

import (
	"path"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// This file reads single shell words: what a program would get for one, and
// how it was typed.

// word is one word of a command.
type word struct {
	// text is what the program gets, with quotes and escapes resolved. Only
	// meaningful when known.
	text string
	// typed is the word as it stands in the command.
	typed string
	// known is false when the word holds something only the shell can resolve,
	// like $FILE or $(ls).
	known bool
	// glob is true when the shell may replace the word with matching paths.
	glob bool
}

// literalWord is a word that means exactly text.
func literalWord(text string) word {
	return word{text: text, typed: text, known: true}
}

// fixed reports whether text is exactly what the program gets.
func (w word) fixed() bool { return w.known && !w.glob }

// program is the name of the program a command's first word runs: its last
// part when it's a path.
func (w word) program() string {
	if !w.fixed() {
		return ""
	}
	return path.Base(w.text)
}

// isOption reports whether the word reads as an option, including one with an
// unknown part, like --shard=$N.
func (w word) isOption() bool {
	if w.known {
		return strings.HasPrefix(w.text, "-")
	}
	return strings.HasPrefix(strings.TrimLeft(w.typed, `"'`), "-")
}

// quoted returns the word as it goes on a command line.
func (w word) quoted() string {
	if !w.fixed() {
		return w.typed
	}
	quoted, err := syntax.Quote(w.text, syntax.LangBash)
	if err != nil {
		return w.typed
	}
	return quoted
}

// wordReader reads the words of one piece of shell source.
type wordReader struct {
	src    string
	getenv func(string) string // for ~, the one expansion that's resolved
}

func (r wordReader) word(node *syntax.Word) word {
	typed := r.source(node)
	text, known := r.literal(node)
	return word{text: text, typed: typed, known: known, glob: known && hasGlob(node)}
}

// source is the text node was parsed from.
func (r wordReader) source(node syntax.Node) string {
	return r.src[node.Pos().Offset():node.End().Offset()]
}

// literal resolves a word's quotes, escapes and leading ~. It returns false
// when the word needs a running shell.
func (r wordReader) literal(node *syntax.Word) (string, bool) {
	needsShell := false
	syntax.Walk(node, func(n syntax.Node) bool {
		switch n.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst, *syntax.ExtGlob:
			needsShell = true
		}
		return !needsShell
	})
	if needsShell {
		return "", false
	}
	text, err := expand.Literal(&expand.Config{Env: expand.FuncEnviron(r.getenv)}, node)
	return text, err == nil
}

// script is the program text in the word after 'sh -c'. Parts only the outer
// shell can resolve stay as typed, so the inner reader sees them as unknown
// too.
func (r wordReader) script(node *syntax.Word) string {
	var b strings.Builder
	for _, part := range node.Parts {
		quoted, isQuoted := part.(*syntax.DblQuoted)
		if !isQuoted {
			b.WriteString(r.partText(part, part))
			continue
		}
		for _, inner := range quoted.Parts {
			b.WriteString(r.partText(inner, &syntax.DblQuoted{Parts: []syntax.WordPart{inner}}))
		}
	}
	return b.String()
}

// partText resolves one part of a word, read in its quotes, or returns its
// source.
func (r wordReader) partText(part, inQuotes syntax.WordPart) string {
	if text, ok := r.literal(&syntax.Word{Parts: []syntax.WordPart{inQuotes}}); ok {
		return text
	}
	return r.source(part)
}

// hasGlob reports whether a word has an unquoted *, ?, [ or {.
func hasGlob(node *syntax.Word) bool {
	for _, part := range node.Parts {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			continue
		}
		for i := 0; i < len(lit.Value); i++ {
			switch lit.Value[i] {
			case '\\':
				i++
			case '*', '?', '[', '{':
				return true
			}
		}
	}
	return false
}
