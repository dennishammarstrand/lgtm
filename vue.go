package main

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
)

// matchLexer picks the lexer for a file, preferring our own where chroma's is weak.
func matchLexer(path string) chroma.Lexer {
	if strings.EqualFold(filepath.Ext(path), ".vue") {
		return vueLexer{}
	}
	return lexers.Match(path)
}

// vueLexer highlights Vue single-file components: <template> as HTML with directive
// values and {{ }} interpolations as TypeScript, <script> as TypeScript and <style>
// as SCSS. chroma's own vue lexer mangles templates. A diff hunk usually starts in the
// middle of a block, so the block is guessed from the hunk's text.
type vueLexer struct{}

var vueConfig = &chroma.Config{Name: "vue", Aliases: []string{"vue"}, Filenames: []string{"*.vue"}}

func (vueLexer) Config() *chroma.Config { return vueConfig }

func (vueLexer) Tokenise(_ *chroma.TokeniseOptions, text string) (chroma.Iterator, error) {
	return chroma.Literator(vueTokens(text)...), nil
}

func (l vueLexer) SetRegistry(*chroma.LexerRegistry) chroma.Lexer { return l }
func (l vueLexer) SetAnalyser(func(string) float32) chroma.Lexer  { return l }
func (vueLexer) AnalyseText(string) float32                       { return 0 }

type vueBlock int

const (
	vueMarkup vueBlock = iota
	vueScript
	vueStyle
)

var (
	vueOpenRe     = regexp.MustCompile(`^<(template|script|style)\b`)
	vueCloseRe    = regexp.MustCompile(`^</(template|script|style)\s*>`)
	vueAttrLineRe = regexp.MustCompile(`^(v-[\w-]+|[:@#][\w-]+|[\w-]+)([:.][\w-]+)*=["']|^/?>`)
	cssDeclRe     = regexp.MustCompile(`^-?[a-z]+(-[a-z]+)+\s*:[^;{}]*;$`)
	cssSelectorRe = regexp.MustCompile(`^[.#&:][\w-][^(){};=]*\{$`)
	scriptLineRe  = regexp.MustCompile(`;$|=>|^(import|export|const|let|function|return|if|async|await)\b`)
)

func vueTokens(text string) []chroma.Token {
	lines := strings.SplitAfter(text, "\n")
	block := guessVueBlock(lines)
	var out []chroma.Token
	var seg strings.Builder
	segBlock := block
	flush := func() {
		if seg.Len() > 0 {
			out = append(out, lexVueBlock(segBlock, seg.String())...)
			seg.Reset()
		}
	}
	for _, l := range lines {
		if l == "" {
			continue
		}
		lineBlock, next := block, block
		if m := vueOpenRe.FindStringSubmatch(l); m != nil {
			lineBlock, next = vueMarkup, map[string]vueBlock{"script": vueScript, "style": vueStyle}[m[1]]
		} else if vueCloseRe.MatchString(l) {
			lineBlock, next = vueMarkup, vueMarkup
		}
		if lineBlock != segBlock {
			flush()
			segBlock = lineBlock
		}
		seg.WriteString(l)
		block = next
	}
	flush()
	return out
}

// guessVueBlock decides which block the text starts in: from the first top-level
// closing tag if one comes before any opening tag, otherwise from what the lines
// look like.
func guessVueBlock(lines []string) vueBlock {
	var score [3]int
	for _, l := range lines {
		if m := vueCloseRe.FindStringSubmatch(l); m != nil {
			return map[string]vueBlock{"script": vueScript, "style": vueStyle}[m[1]]
		}
		if vueOpenRe.MatchString(l) {
			break
		}
		t := strings.TrimSpace(l)
		switch {
		case t == "" || t == "}":
		case strings.HasPrefix(t, "<") || strings.Contains(t, "{{") || vueAttrLineRe.MatchString(t):
			score[vueMarkup]++
		case cssDeclRe.MatchString(t) || cssSelectorRe.MatchString(t):
			score[vueStyle]++
		case scriptLineRe.MatchString(t):
			score[vueScript]++
		}
	}
	best := vueMarkup
	for b := range score {
		if score[b] > score[best] {
			best = vueBlock(b)
		}
	}
	return best
}

func lexVueBlock(b vueBlock, text string) []chroma.Token {
	switch b {
	case vueScript:
		return scriptTokens(text)
	case vueStyle:
		return refineTokens(subTokens(scssLexer, text), false)
	}
	// A hunk can start inside a multi-line tag (a ">" before any "<"); lex it as if
	// the tag were opened so its attributes still highlight.
	const opener = "<x "
	lt, gt := strings.Index(text, "<"), strings.Index(text, ">")
	if gt >= 0 && (lt < 0 || gt < lt) {
		return vueTemplate(dropPrefix(subTokens(htmlLexer, opener+text), len(opener)))
	}
	return vueTemplate(subTokens(htmlLexer, text))
}

// vueTemplate fixes up HTML tokens for Vue: @event and #slot names, and directive
// values and {{ }} interpolations highlighted as TypeScript. HTML tokens are not
// refined, so tag brackets stay punctuation even when a hunk starts mid-tag.
func vueTemplate(toks []chroma.Token) []chroma.Token {
	out := make([]chroma.Token, 0, len(toks))
	attr, prevAttr := "", false
	for i, t := range toks {
		isAttr := t.Type == chroma.NameAttribute ||
			(t.Type == chroma.Error && strings.Contains("@#.:", t.Value) && len(t.Value) == 1)
		if isAttr {
			t.Type = chroma.NameAttribute
			if !prevAttr {
				attr = ""
			}
			attr += t.Value
		}
		prevAttr = isAttr
		switch {
		case t.Type.InCategory(chroma.LiteralString) && isDirective(attr) && isQuoted(t.Value) &&
			prevToken(toks, i) >= 0 && toks[prevToken(toks, i)].Value == "=":
			q := t.Value[:1]
			out = append(out, chroma.Token{Type: t.Type, Value: q})
			out = append(out, exprTokens(t.Value[1:len(t.Value)-1])...)
			out = append(out, chroma.Token{Type: t.Type, Value: q})
		case t.Type == chroma.Text && strings.Contains(t.Value, "{{"):
			out = append(out, interpolations(t.Value)...)
		default:
			out = append(out, t)
		}
	}
	return out
}

func isDirective(attr string) bool {
	return strings.HasPrefix(attr, "v-") || strings.HasPrefix(attr, ":") ||
		strings.HasPrefix(attr, "@") || strings.HasPrefix(attr, "#")
}

func isQuoted(v string) bool {
	return len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0]
}

func interpolations(text string) []chroma.Token {
	var out []chroma.Token
	for {
		start := strings.Index(text, "{{")
		end := strings.Index(text[max(start, 0):], "}}")
		if start < 0 || end < 0 {
			break
		}
		end += start
		if start > 0 {
			out = append(out, chroma.Token{Type: chroma.Text, Value: text[:start]})
		}
		out = append(out, chroma.Token{Type: chroma.Punctuation, Value: "{{"})
		out = append(out, exprTokens(text[start+2:end])...)
		out = append(out, chroma.Token{Type: chroma.Punctuation, Value: "}}"})
		text = text[end+2:]
	}
	if text != "" {
		out = append(out, chroma.Token{Type: chroma.Text, Value: text})
	}
	return out
}

func scriptTokens(text string) []chroma.Token {
	return refineTokens(subTokens(tsLexer, text), true)
}

var tsBuiltinTypes = map[string]bool{
	"string": true, "number": true, "boolean": true, "any": true, "unknown": true, "never": true,
	"void": true, "object": true, "symbol": true, "bigint": true, "undefined": true, "null": true,
}

// exprTokens lexes a template expression in parentheses, so that an object literal
// like { active: isOn } is not read as a block. Template expressions have no type
// annotations, so the "type" chroma sees after a colon is really a value.
func exprTokens(text string) []chroma.Token {
	toks := subTokens(tsLexer, "("+text+")")
	if len(toks) == 1 && toks[0].Type == chroma.Text {
		return scriptTokens(text)
	}
	toks = dropSuffix(dropPrefix(toks, 1), 1)
	for i, t := range toks {
		if t.Type == chroma.KeywordType && !tsBuiltinTypes[t.Value] {
			toks[i].Type = chroma.NameOther
		}
	}
	return refineTokens(toks, true)
}

var (
	tsLexer   = chroma.Coalesce(lexers.Get("TypeScript"))
	scssLexer = chroma.Coalesce(lexers.Get("SCSS"))
	htmlLexer = chroma.Coalesce(lexers.Get("HTML"))
)

// subTokens lexes text, falling back to plain text if that fails or would not
// reproduce the text exactly.
func subTokens(l chroma.Lexer, text string) []chroma.Token {
	if text == "" {
		return nil
	}
	if it, err := l.Tokenise(&chroma.TokeniseOptions{State: "root", Nested: true}, text); err == nil {
		toks := it.Tokens()
		var b strings.Builder
		for _, t := range toks {
			b.WriteString(t.Value)
		}
		if b.String() == text {
			return toks
		}
	}
	return []chroma.Token{{Type: chroma.Text, Value: text}}
}

// dropPrefix removes the first n bytes of text from a token stream.
func dropPrefix(toks []chroma.Token, n int) []chroma.Token {
	for len(toks) > 0 && n > 0 {
		if len(toks[0].Value) > n {
			toks[0].Value = toks[0].Value[n:]
			break
		}
		n -= len(toks[0].Value)
		toks = toks[1:]
	}
	return toks
}

// dropSuffix removes the last n bytes of text from a token stream.
func dropSuffix(toks []chroma.Token, n int) []chroma.Token {
	for len(toks) > 0 && n > 0 {
		last := &toks[len(toks)-1]
		if len(last.Value) > n {
			last.Value = last.Value[:len(last.Value)-n]
			break
		}
		n -= len(last.Value)
		toks = toks[:len(toks)-1]
	}
	return toks
}
