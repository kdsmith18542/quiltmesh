package tokenizer

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrTemplateUnsupported reports a chat template construct outside the
// bounded, data-only Jinja subset supported by the requester.
var ErrTemplateUnsupported = errors.New("tokenizer: unsupported chat template")

const (
	maxChatTemplateBytes  = 128 << 10
	maxChatTemplateNodes  = 20000
	maxChatTemplateOps    = 200000
	maxChatTemplateLoops  = 10000
	maxChatTemplateOutput = 1 << 20
	maxChatTemplateDepth  = 64
)

// ChatMessage is one role-tagged message passed to the manifest chat
// template. Content stays in memory only.
type ChatMessage struct {
	Role    string
	Content string
}

// ChatOptions controls chat-template variables. AddGenerationPrompt appends
// the template's assistant generation prefix when true; EnableThinking is
// passed to templates that define it (nil leaves it undefined).
type ChatOptions struct {
	AddGenerationPrompt bool
	EnableThinking      *bool
}

type tplTokenKind int

const (
	tplKindText tplTokenKind = iota
	tplKindExpr
	tplKindStmt
)

type tplToken struct {
	kind tplTokenKind
	text string
}

func isTplSpace(r rune) bool { return unicode.IsSpace(r) }

func trimTplLeft(s string) string  { return strings.TrimLeftFunc(s, isTplSpace) }
func trimTplRight(s string) string { return strings.TrimRightFunc(s, isTplSpace) }

func findTplTagEnd(src string, start int, closeA, closeB byte) (int, error) {
	var quote byte
	escaped := false
	for i := start; i+1 < len(src); i++ {
		c := src[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == closeA && src[i+1] == closeB {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%w: unterminated tag", ErrTemplateUnsupported)
}

func lexTemplate(src string) ([]tplToken, error) {
	if len(src) == 0 || len(src) > maxChatTemplateBytes {
		return nil, fmt.Errorf("%w: template size", ErrTemplateUnsupported)
	}
	var out []tplToken
	trimNext := false
	appendText := func(text string) {
		if trimNext {
			text = trimTplLeft(text)
			trimNext = false
		}
		if text == "" {
			return
		}
		if len(out) > 0 && out[len(out)-1].kind == tplKindText {
			out[len(out)-1].text += text
			return
		}
		out = append(out, tplToken{kind: tplKindText, text: text})
	}
	i := 0
	for i < len(src) {
		rel := -1
		var closeA, closeB byte
		for _, cand := range []struct {
			open   string
			ca, cb byte
		}{{"{{", '}', '}'}, {"{%", '%', '}'}, {"{#", '#', '}'}} {
			idx := strings.Index(src[i:], cand.open)
			if idx >= 0 && (rel < 0 || idx < rel) {
				rel = idx
				closeA, closeB = cand.ca, cand.cb
			}
		}
		if rel < 0 {
			appendText(src[i:])
			break
		}
		open := i + rel
		if open > i {
			appendText(src[i:open])
		}
		kindByte := src[open+1]
		innerStart := open + 2
		end, err := findTplTagEnd(src, innerStart, closeA, closeB)
		if err != nil {
			return nil, err
		}
		innerEnd := end
		trimLeft := false
		if innerStart < innerEnd && src[innerStart] == '-' {
			trimLeft = true
			innerStart++
		}
		trimRight := false
		if innerEnd > innerStart && src[innerEnd-1] == '-' {
			trimRight = true
			innerEnd--
		}
		if trimLeft && len(out) > 0 && out[len(out)-1].kind == tplKindText {
			out[len(out)-1].text = trimTplRight(out[len(out)-1].text)
			if out[len(out)-1].text == "" {
				out = out[:len(out)-1]
			}
		}
		inner := strings.TrimSpace(src[innerStart:innerEnd])
		switch kindByte {
		case '{':
			if inner == "" {
				return nil, fmt.Errorf("%w: empty expression", ErrTemplateUnsupported)
			}
			out = append(out, tplToken{kind: tplKindExpr, text: inner})
		case '%':
			if inner == "" {
				return nil, fmt.Errorf("%w: empty statement", ErrTemplateUnsupported)
			}
			out = append(out, tplToken{kind: tplKindStmt, text: inner})
		case '#':
			// comment ignored
		}
		if trimRight {
			trimNext = true
		}
		i = end + 2
	}
	return out, nil
}

// ---- Template AST ----

type tplNode interface{ isTplNode() }

type tplTextNode struct{ text string }
type tplExprNode struct{ expr tplExpr }
type tplSetNode struct {
	target []string
	expr   tplExpr
}
type tplBranch struct {
	cond tplExpr
	body []tplNode
}
type tplIfNode struct {
	branches []tplBranch
	elseBody []tplNode
}
type tplForNode struct {
	varName  string
	iter     tplExpr
	body     []tplNode
	elseBody []tplNode
}

func (*tplTextNode) isTplNode() {}
func (*tplExprNode) isTplNode() {}
func (*tplSetNode) isTplNode()  {}
func (*tplIfNode) isTplNode()   {}
func (*tplForNode) isTplNode()  {}

type chatTemplate struct {
	nodes []tplNode
}

type tplParser struct {
	tokens []tplToken
	pos    int
	depth  int
}

func splitStmtWord(text string) (string, string) {
	text = strings.TrimSpace(text)
	i := 0
	for i < len(text) && (isIdentStart(text[i]) || (i > 0 && isIdentPart(text[i]))) {
		i++
	}
	if i == 0 {
		return "", text
	}
	return text[:i], strings.TrimSpace(text[i:])
}

func parseTemplate(src string) (*chatTemplate, error) {
	tokens, err := lexTemplate(src)
	if err != nil {
		return nil, err
	}
	p := &tplParser{tokens: tokens}
	nodes, stop, rest, err := p.parseBody(nil)
	if err != nil {
		return nil, err
	}
	if stop != "" {
		return nil, fmt.Errorf("%w: unexpected block", ErrTemplateUnsupported)
	}
	_ = rest
	if countTplNodes(nodes) > maxChatTemplateNodes {
		return nil, fmt.Errorf("%w: too many nodes", ErrTemplateUnsupported)
	}
	return &chatTemplate{nodes: nodes}, nil
}

func countTplNodes(nodes []tplNode) int {
	n := 0
	for _, node := range nodes {
		n++
		switch x := node.(type) {
		case *tplIfNode:
			for _, b := range x.branches {
				n += countTplNodes(b.body)
			}
			n += countTplNodes(x.elseBody)
		case *tplForNode:
			n += countTplNodes(x.body) + countTplNodes(x.elseBody)
		}
		if n > maxChatTemplateNodes {
			return n
		}
	}
	return n
}

func (p *tplParser) parseBody(stops map[string]bool) ([]tplNode, string, string, error) {
	var nodes []tplNode
	for p.pos < len(p.tokens) {
		tok := p.tokens[p.pos]
		p.pos++
		switch tok.kind {
		case tplKindText:
			nodes = append(nodes, &tplTextNode{text: tok.text})
		case tplKindExpr:
			expr, err := parseExprString(tok.text)
			if err != nil {
				return nil, "", "", err
			}
			nodes = append(nodes, &tplExprNode{expr: expr})
		case tplKindStmt:
			word, rest := splitStmtWord(tok.text)
			if stops != nil && stops[word] {
				return nodes, word, rest, nil
			}
			switch word {
			case "if":
				if p.depth >= maxChatTemplateDepth {
					return nil, "", "", fmt.Errorf("%w: nesting", ErrTemplateUnsupported)
				}
				cond, err := parseExprString(rest)
				if err != nil {
					return nil, "", "", err
				}
				p.depth++
				body, stop, stopRest, err := p.parseBody(map[string]bool{"elif": true, "else": true, "endif": true})
				p.depth--
				if err != nil {
					return nil, "", "", err
				}
				in := &tplIfNode{branches: []tplBranch{{cond: cond, body: body}}}
				for stop == "elif" {
					c, err := parseExprString(stopRest)
					if err != nil {
						return nil, "", "", err
					}
					p.depth++
					b, st, sr, err := p.parseBody(map[string]bool{"elif": true, "else": true, "endif": true})
					p.depth--
					if err != nil {
						return nil, "", "", err
					}
					in.branches = append(in.branches, tplBranch{cond: c, body: b})
					stop, stopRest = st, sr
				}
				if stop == "else" {
					if strings.TrimSpace(stopRest) != "" {
						return nil, "", "", fmt.Errorf("%w: else", ErrTemplateUnsupported)
					}
					p.depth++
					b, st, sr, err := p.parseBody(map[string]bool{"endif": true})
					p.depth--
					if err != nil {
						return nil, "", "", err
					}
					if st != "endif" || strings.TrimSpace(sr) != "" {
						return nil, "", "", fmt.Errorf("%w: missing endif", ErrTemplateUnsupported)
					}
					in.elseBody = b
				} else if stop != "endif" || strings.TrimSpace(stopRest) != "" {
					return nil, "", "", fmt.Errorf("%w: missing endif", ErrTemplateUnsupported)
				}
				nodes = append(nodes, in)
			case "for":
				varName, exprSrc, ok := parseForHeader(rest)
				if !ok {
					return nil, "", "", fmt.Errorf("%w: for", ErrTemplateUnsupported)
				}
				iter, err := parseExprString(exprSrc)
				if err != nil {
					return nil, "", "", err
				}
				p.depth++
				body, stop, stopRest, err := p.parseBody(map[string]bool{"else": true, "endfor": true})
				p.depth--
				if err != nil {
					return nil, "", "", err
				}
				fn := &tplForNode{varName: varName, iter: iter, body: body}
				if stop == "else" {
					if strings.TrimSpace(stopRest) != "" {
						return nil, "", "", fmt.Errorf("%w: for else", ErrTemplateUnsupported)
					}
					p.depth++
					b, st, sr, err := p.parseBody(map[string]bool{"endfor": true})
					p.depth--
					if err != nil {
						return nil, "", "", err
					}
					if st != "endfor" || strings.TrimSpace(sr) != "" {
						return nil, "", "", fmt.Errorf("%w: missing endfor", ErrTemplateUnsupported)
					}
					fn.elseBody = b
				} else if stop != "endfor" || strings.TrimSpace(stopRest) != "" {
					return nil, "", "", fmt.Errorf("%w: missing endfor", ErrTemplateUnsupported)
				}
				nodes = append(nodes, fn)
			case "set":
				target, rhs, ok := splitSetHeader(rest)
				if !ok {
					return nil, "", "", fmt.Errorf("%w: set", ErrTemplateUnsupported)
				}
				parts := strings.Split(target, ".")
				if len(parts) == 0 || len(parts) > 2 {
					return nil, "", "", fmt.Errorf("%w: set target", ErrTemplateUnsupported)
				}
				for _, part := range parts {
					if !isValidIdent(part) {
						return nil, "", "", fmt.Errorf("%w: set target", ErrTemplateUnsupported)
					}
				}
				expr, err := parseExprString(rhs)
				if err != nil {
					return nil, "", "", err
				}
				nodes = append(nodes, &tplSetNode{target: parts, expr: expr})
			case "":
				return nil, "", "", fmt.Errorf("%w: statement", ErrTemplateUnsupported)
			default:
				return nil, "", "", fmt.Errorf("%w: statement %s", ErrTemplateUnsupported, word)
			}
		}
	}
	if stops != nil {
		return nil, "", "", fmt.Errorf("%w: missing closing block", ErrTemplateUnsupported)
	}
	return nodes, "", "", nil
}

func parseForHeader(rest string) (string, string, bool) {
	rest = strings.TrimSpace(rest)
	i := 0
	for i < len(rest) && isIdentPart(rest[i]) {
		i++
	}
	if i == 0 {
		return "", "", false
	}
	name := rest[:i]
	after := strings.TrimSpace(rest[i:])
	if !strings.HasPrefix(after, "in") || len(after) <= 2 || !isSpaceByte(after[2]) {
		return "", "", false
	}
	if !isValidIdent(name) {
		return "", "", false
	}
	return name, strings.TrimSpace(after[2:]), true
}

func isSpaceByte(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

func splitSetHeader(rest string) (string, string, bool) {
	rest = strings.TrimSpace(rest)
	// find first '=' outside quotes/parens
	var quote byte
	escaped := false
	depth := 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if quote != 0 {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		switch c {
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case '=':
			if depth == 0 {
				target := strings.TrimSpace(rest[:i])
				rhs := strings.TrimSpace(rest[i+1:])
				if target == "" || rhs == "" {
					return "", "", false
				}
				return target, rhs, true
			}
		}
	}
	return "", "", false
}

// ---- Expression lexer/parser ----

type exprTokKind int

const (
	exprEOF exprTokKind = iota
	exprIdent
	exprString
	exprInt
	exprFloat
	exprOp
)

type exprToken struct {
	kind exprTokKind
	text string
	i64  int64
	f64  float64
	str  string
}

func isIdentStart(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
func isIdentPart(b byte) bool { return isIdentStart(b) || (b >= '0' && b <= '9') }
func isValidIdent(s string) bool {
	if s == "" || !isIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isIdentPart(s[i]) {
			return false
		}
	}
	return true
}

func lexExpr(src string) ([]exprToken, error) {
	var out []exprToken
	i := 0
	for i < len(src) {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if isIdentStart(c) {
			start := i
			i++
			for i < len(src) && isIdentPart(src[i]) {
				i++
			}
			out = append(out, exprToken{kind: exprIdent, text: src[start:i]})
			continue
		}
		if c >= '0' && c <= '9' {
			start := i
			isFloat := false
			for i < len(src) && ((src[i] >= '0' && src[i] <= '9') || src[i] == '.') {
				if src[i] == '.' {
					if isFloat {
						break
					}
					isFloat = true
				}
				i++
			}
			text := src[start:i]
			if isFloat {
				f, err := strconv.ParseFloat(text, 64)
				if err != nil {
					return nil, fmt.Errorf("%w: number", ErrTemplateUnsupported)
				}
				out = append(out, exprToken{kind: exprFloat, text: text, f64: f})
			} else {
				n, err := strconv.ParseInt(text, 10, 64)
				if err != nil {
					return nil, fmt.Errorf("%w: number", ErrTemplateUnsupported)
				}
				out = append(out, exprToken{kind: exprInt, text: text, i64: n})
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote := c
			i++
			var b strings.Builder
			closed := false
			for i < len(src) {
				ch := src[i]
				if ch == '\\' {
					i++
					if i >= len(src) {
						return nil, fmt.Errorf("%w: string escape", ErrTemplateUnsupported)
					}
					switch src[i] {
					case 'n':
						b.WriteByte('\n')
					case 't':
						b.WriteByte('\t')
					case 'r':
						b.WriteByte('\r')
					case '\\':
						b.WriteByte('\\')
					case '\'':
						b.WriteByte('\'')
					case '"':
						b.WriteByte('"')
					case 'u':
						if i+4 >= len(src) {
							return nil, fmt.Errorf("%w: unicode escape", ErrTemplateUnsupported)
						}
						v, err := strconv.ParseInt(src[i+1:i+5], 16, 32)
						if err != nil {
							return nil, fmt.Errorf("%w: unicode escape", ErrTemplateUnsupported)
						}
						b.WriteRune(rune(v))
						i += 4
					default:
						b.WriteByte(src[i])
					}
					i++
					continue
				}
				if ch == quote {
					i++
					closed = true
					break
				}
				b.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, fmt.Errorf("%w: unterminated string", ErrTemplateUnsupported)
			}
			out = append(out, exprToken{kind: exprString, text: b.String(), str: b.String()})
			continue
		}
		// multi-char operators
		if i+1 < len(src) {
			two := src[i : i+2]
			switch two {
			case "==", "!=", "<=", ">=", "//", "**":
				out = append(out, exprToken{kind: exprOp, text: two})
				i += 2
				continue
			}
		}
		switch c {
		case '+', '-', '*', '/', '%', '|', '(', ')', '[', ']', '.', ',', ':', '=', '~', '<', '>':
			out = append(out, exprToken{kind: exprOp, text: string(c)})
			i++
		default:
			return nil, fmt.Errorf("%w: expression character", ErrTemplateUnsupported)
		}
	}
	out = append(out, exprToken{kind: exprEOF})
	return out, nil
}

type exprParser struct {
	tokens []exprToken
	pos    int
}
type tplExpr interface{}
type exprLiteral struct{ v any }
type exprVar struct{ name string }
type exprUnary struct {
	op string
	x  tplExpr
}
type exprBinary struct {
	op   string
	l, r tplExpr
}
type exprAttr struct {
	base tplExpr
	name string
}
type exprIndex struct {
	base, idx tplExpr
}
type exprSlice struct {
	base              tplExpr
	start, stop, step tplExpr
}
type exprCall struct {
	target tplExpr
	args   []tplExpr
	kwargs map[string]tplExpr
}
type exprList struct{ items []tplExpr }
type exprFilter struct {
	base   tplExpr
	name   string
	args   []tplExpr
	kwargs map[string]tplExpr
}
type exprTest struct {
	base tplExpr
	name string
	neg  bool
	args []tplExpr
}
type exprTernary struct {
	thenExpr, cond, elseExpr tplExpr
}

func (p *exprParser) peek() exprToken {
	if p.pos >= len(p.tokens) {
		return exprToken{kind: exprEOF}
	}
	return p.tokens[p.pos]
}
func (p *exprParser) next() exprToken {
	t := p.peek()
	if p.pos < len(p.tokens) {
		p.pos++
	}
	return t
}
func (p *exprParser) matchOp(op string) bool {
	if p.peek().kind == exprOp && p.peek().text == op {
		p.pos++
		return true
	}
	return false
}
func (p *exprParser) matchIdent(word string) bool {
	if p.peek().kind == exprIdent && p.peek().text == word {
		p.pos++
		return true
	}
	return false
}
func (p *exprParser) expectOp(op string) error {
	if !p.matchOp(op) {
		return fmt.Errorf("%w: expected operator", ErrTemplateUnsupported)
	}
	return nil
}

func parseExprString(src string) (tplExpr, error) {
	toks, err := lexExpr(src)
	if err != nil {
		return nil, err
	}
	p := &exprParser{tokens: toks}
	e, err := p.parseTernary()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != exprEOF {
		return nil, fmt.Errorf("%w: trailing expression", ErrTemplateUnsupported)
	}
	return e, nil
}

func (p *exprParser) parseTernary() (tplExpr, error) {
	thenExpr, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind == exprIdent && p.peek().text == "if" {
		p.next()
		cond, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if !p.matchIdent("else") {
			return nil, fmt.Errorf("%w: ternary", ErrTemplateUnsupported)
		}
		elseExpr, err := p.parseTernary()
		if err != nil {
			return nil, err
		}
		return &exprTernary{thenExpr: thenExpr, cond: cond, elseExpr: elseExpr}, nil
	}
	return thenExpr, nil
}

func (p *exprParser) parseOr() (tplExpr, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.matchIdent("or") {
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: "or", l: left, r: right}
	}
	return left, nil
}

func (p *exprParser) parseAnd() (tplExpr, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.matchIdent("and") {
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: "and", l: left, r: right}
	}
	return left, nil
}

func (p *exprParser) parseNot() (tplExpr, error) {
	if p.matchIdent("not") {
		x, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &exprUnary{op: "not", x: x}, nil
	}
	return p.parseComparison()
}

func (p *exprParser) parseComparison() (tplExpr, error) {
	left, err := p.parseConcat()
	if err != nil {
		return nil, err
	}
	for {
		tok := p.peek()
		if tok.kind == exprOp && (tok.text == "==" || tok.text == "!=" || tok.text == "<" || tok.text == "<=" || tok.text == ">" || tok.text == ">=") {
			p.next()
			right, err := p.parseConcat()
			if err != nil {
				return nil, err
			}
			left = &exprBinary{op: tok.text, l: left, r: right}
			continue
		}
		if tok.kind == exprIdent && tok.text == "in" {
			p.next()
			right, err := p.parseConcat()
			if err != nil {
				return nil, err
			}
			left = &exprBinary{op: "in", l: left, r: right}
			continue
		}
		if tok.kind == exprIdent && tok.text == "not" && p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].kind == exprIdent && p.tokens[p.pos+1].text == "in" {
			p.next()
			p.next()
			right, err := p.parseConcat()
			if err != nil {
				return nil, err
			}
			left = &exprBinary{op: "not in", l: left, r: right}
			continue
		}
		if tok.kind == exprIdent && tok.text == "is" {
			p.next()
			neg := p.matchIdent("not")
			nameTok := p.next()
			if nameTok.kind != exprIdent {
				return nil, fmt.Errorf("%w: test", ErrTemplateUnsupported)
			}
			var args []tplExpr
			if p.matchOp("(") {
				a, _, err := p.parseCallArgs()
				if err != nil {
					return nil, err
				}
				args = a
			}
			left = &exprTest{base: left, name: nameTok.text, neg: neg, args: args}
			continue
		}
		break
	}
	return left, nil
}

func (p *exprParser) parseConcat() (tplExpr, error) {
	left, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}
	for p.matchOp("~") {
		right, err := p.parseAdditive()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: "~", l: left, r: right}
	}
	return left, nil
}

func (p *exprParser) parseAdditive() (tplExpr, error) {
	left, err := p.parseMultiplicative()
	if err != nil {
		return nil, err
	}
	for {
		tok := p.peek()
		if tok.kind != exprOp || (tok.text != "+" && tok.text != "-") {
			break
		}
		p.next()
		right, err := p.parseMultiplicative()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: tok.text, l: left, r: right}
	}
	return left, nil
}

func (p *exprParser) parseMultiplicative() (tplExpr, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for {
		tok := p.peek()
		if tok.kind != exprOp || (tok.text != "*" && tok.text != "/" && tok.text != "//" && tok.text != "%" && tok.text != "**") {
			break
		}
		p.next()
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = &exprBinary{op: tok.text, l: left, r: right}
	}
	return left, nil
}

func (p *exprParser) parseUnary() (tplExpr, error) {
	if p.peek().kind == exprOp && (p.peek().text == "-" || p.peek().text == "+") {
		op := p.next().text
		x, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		if op == "+" {
			return x, nil
		}
		return &exprUnary{op: op, x: x}, nil
	}
	return p.parsePostfix()
}

func (p *exprParser) parsePostfix() (tplExpr, error) {
	base, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for {
		switch {
		case p.matchOp("."):
			tok := p.next()
			if tok.kind != exprIdent {
				return nil, fmt.Errorf("%w: attribute", ErrTemplateUnsupported)
			}
			base = &exprAttr{base: base, name: tok.text}
		case p.matchOp("["):
			if p.matchOp(":") {
				var stop, step tplExpr
				if p.peek().kind != exprOp || (p.peek().text != "]" && p.peek().text != ":") {
					stop, err = p.parseTernary()
					if err != nil {
						return nil, err
					}
				}
				if p.matchOp(":") {
					if p.peek().kind != exprOp || p.peek().text != "]" {
						step, err = p.parseTernary()
						if err != nil {
							return nil, err
						}
					}
				}
				if err := p.expectOp("]"); err != nil {
					return nil, err
				}
				base = &exprSlice{base: base, stop: stop, step: step}
				continue
			}
			first, err := p.parseTernary()
			if err != nil {
				return nil, err
			}
			if p.matchOp("]") {
				base = &exprIndex{base: base, idx: first}
				continue
			}
			if !p.matchOp(":") {
				return nil, fmt.Errorf("%w: index", ErrTemplateUnsupported)
			}
			var stop, step tplExpr
			if p.peek().kind != exprOp || (p.peek().text != "]" && p.peek().text != ":") {
				stop, err = p.parseTernary()
				if err != nil {
					return nil, err
				}
			}
			if p.matchOp(":") {
				if p.peek().kind != exprOp || p.peek().text != "]" {
					step, err = p.parseTernary()
					if err != nil {
						return nil, err
					}
				}
			}
			if err := p.expectOp("]"); err != nil {
				return nil, err
			}
			base = &exprSlice{base: base, start: first, stop: stop, step: step}
		case p.matchOp("("):
			args, kwargs, err := p.parseCallArgsAfterOpen()
			if err != nil {
				return nil, err
			}
			base = &exprCall{target: base, args: args, kwargs: kwargs}
		case p.matchOp("|"):
			tok := p.next()
			if tok.kind != exprIdent {
				return nil, fmt.Errorf("%w: filter", ErrTemplateUnsupported)
			}
			var args []tplExpr
			var kwargs map[string]tplExpr
			if p.matchOp("(") {
				args, kwargs, err = p.parseCallArgsAfterOpen()
				if err != nil {
					return nil, err
				}
			}
			base = &exprFilter{base: base, name: tok.text, args: args, kwargs: kwargs}
		default:
			return base, nil
		}
	}
}

func (p *exprParser) parseCallArgs() ([]tplExpr, map[string]tplExpr, error) {
	return p.parseCallArgsAfterOpen()
}

func (p *exprParser) parseCallArgsAfterOpen() ([]tplExpr, map[string]tplExpr, error) {
	var args []tplExpr
	kwargs := map[string]tplExpr{}
	if p.matchOp(")") {
		return args, kwargs, nil
	}
	for {
		if p.peek().kind == exprIdent && p.pos+1 < len(p.tokens) && p.tokens[p.pos+1].kind == exprOp && p.tokens[p.pos+1].text == "=" {
			name := p.next().text
			p.next()
			val, err := p.parseTernary()
			if err != nil {
				return nil, nil, err
			}
			kwargs[name] = val
		} else {
			val, err := p.parseTernary()
			if err != nil {
				return nil, nil, err
			}
			if len(kwargs) > 0 {
				return nil, nil, fmt.Errorf("%w: positional after keyword", ErrTemplateUnsupported)
			}
			args = append(args, val)
		}
		if p.matchOp(")") {
			break
		}
		if err := p.expectOp(","); err != nil {
			return nil, nil, err
		}
		if p.matchOp(")") {
			break
		}
	}
	return args, kwargs, nil
}

func (p *exprParser) parsePrimary() (tplExpr, error) {
	tok := p.next()
	switch tok.kind {
	case exprInt:
		return &exprLiteral{v: tok.i64}, nil
	case exprFloat:
		return &exprLiteral{v: tok.f64}, nil
	case exprString:
		return &exprLiteral{v: tok.str}, nil
	case exprIdent:
		switch tok.text {
		case "true", "True":
			return &exprLiteral{v: true}, nil
		case "false", "False":
			return &exprLiteral{v: false}, nil
		case "none", "None", "null":
			return &exprLiteral{v: nil}, nil
		}
		return &exprVar{name: tok.text}, nil
	case exprOp:
		if tok.text == "(" {
			e, err := p.parseTernary()
			if err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			return e, nil
		}
		if tok.text == "[" {
			var items []tplExpr
			if !p.matchOp("]") {
				for {
					item, err := p.parseTernary()
					if err != nil {
						return nil, err
					}
					items = append(items, item)
					if p.matchOp("]") {
						break
					}
					if err := p.expectOp(","); err != nil {
						return nil, err
					}
					if p.matchOp("]") {
						break
					}
				}
			}
			return &exprList{items: items}, nil
		}
	}
	return nil, fmt.Errorf("%w: expression", ErrTemplateUnsupported)
}

// ---- Evaluator ----

type tplUndefined struct{}

var undefinedVal = tplUndefined{}

type tplLoop struct {
	index, index0, length int
	first, last           bool
	revindex, revindex0   int
}

type tplBuiltin struct{ name string }
type tplBoundMethod struct {
	base any
	name string
}

type tplEval struct {
	scopes []map[string]any
	steps  int
	out    strings.Builder
}

func (e *tplEval) step() error {
	e.steps++
	if e.steps > maxChatTemplateOps {
		return fmt.Errorf("%w: evaluation limit", ErrTemplateUnsupported)
	}
	return nil
}

func (e *tplEval) lookup(name string) any {
	for i := len(e.scopes) - 1; i >= 0; i-- {
		if v, ok := e.scopes[i][name]; ok {
			return v
		}
	}
	switch name {
	case "namespace", "range", "dict":
		return tplBuiltin{name: name}
	}
	return undefinedVal
}

func (e *tplEval) setLocal(name string, v any) {
	if len(e.scopes) == 0 {
		e.scopes = append(e.scopes, map[string]any{})
	}
	// Prefer an existing scope that defines the name so top-level names stay
	// visible; otherwise write to the innermost scope.
	for i := len(e.scopes) - 1; i >= 0; i-- {
		if _, ok := e.scopes[i][name]; ok {
			e.scopes[i][name] = v
			return
		}
	}
	e.scopes[len(e.scopes)-1][name] = v
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil, tplUndefined:
		return false
	case bool:
		return x
	case int64:
		return x != 0
	case int:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case *tplLoop:
		return true
	default:
		return true
	}
}

func numberValue(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case float64:
		return x, true
	default:
		return 0, false
	}
}

func intValue(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		if math.Trunc(x) == x {
			return int64(x), true
		}
	}
	return 0, false
}

func toString(v any) string {
	switch x := v.(type) {
	case nil, tplUndefined:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return ""
	}
}

func valuesEqual(a, b any) bool {
	if _, ok := a.(tplUndefined); ok {
		_, ok2 := b.(tplUndefined)
		return ok2
	}
	if _, ok := b.(tplUndefined); ok {
		return false
	}
	ai, aok := intValue(a)
	bi, bok := intValue(b)
	if aok && bok {
		return ai == bi
	}
	af, aok2 := numberValue(a)
	bf, bok2 := numberValue(b)
	if aok2 && bok2 {
		return af == bf
	}
	switch x := a.(type) {
	case string:
		y, ok := b.(string)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case nil:
		return b == nil
	}
	return false
}

func (e *tplEval) evalExpr(x tplExpr) (any, error) {
	if err := e.step(); err != nil {
		return nil, err
	}
	switch n := x.(type) {
	case *exprLiteral:
		return n.v, nil
	case *exprVar:
		return e.lookup(n.name), nil
	case *exprList:
		out := make([]any, 0, len(n.items))
		for _, item := range n.items {
			v, err := e.evalExpr(item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case *exprUnary:
		v, err := e.evalExpr(n.x)
		if err != nil {
			return nil, err
		}
		switch n.op {
		case "not":
			return !truthy(v), nil
		case "-":
			switch num := v.(type) {
			case int64:
				return -num, nil
			case float64:
				return -num, nil
			default:
				return nil, fmt.Errorf("%w: unary minus", ErrTemplateUnsupported)
			}
		}
		return nil, fmt.Errorf("%w: unary", ErrTemplateUnsupported)
	case *exprBinary:
		if n.op == "and" {
			l, err := e.evalExpr(n.l)
			if err != nil {
				return nil, err
			}
			if !truthy(l) {
				return l, nil
			}
			return e.evalExpr(n.r)
		}
		if n.op == "or" {
			l, err := e.evalExpr(n.l)
			if err != nil {
				return nil, err
			}
			if truthy(l) {
				return l, nil
			}
			return e.evalExpr(n.r)
		}
		l, err := e.evalExpr(n.l)
		if err != nil {
			return nil, err
		}
		r, err := e.evalExpr(n.r)
		if err != nil {
			return nil, err
		}
		return evalBinary(n.op, l, r)
	case *exprAttr:
		base, err := e.evalExpr(n.base)
		if err != nil {
			return nil, err
		}
		switch b := base.(type) {
		case map[string]any:
			if v, ok := b[n.name]; ok {
				return v, nil
			}
			return undefinedVal, nil
		case *tplLoop:
			switch n.name {
			case "index":
				return int64(b.index), nil
			case "index0":
				return int64(b.index0), nil
			case "length":
				return int64(b.length), nil
			case "first":
				return b.first, nil
			case "last":
				return b.last, nil
			case "revindex":
				return int64(b.revindex), nil
			case "revindex0":
				return int64(b.revindex0), nil
			}
			return undefinedVal, nil
		case tplUndefined:
			return undefinedVal, nil
		case string:
			return tplBoundMethod{base: b, name: n.name}, nil
		default:
			return nil, fmt.Errorf("%w: attribute on %T", ErrTemplateUnsupported, base)
		}
	case *exprIndex:
		base, err := e.evalExpr(n.base)
		if err != nil {
			return nil, err
		}
		idxVal, err := e.evalExpr(n.idx)
		if err != nil {
			return nil, err
		}
		idx, ok := intValue(idxVal)
		if !ok {
			return nil, fmt.Errorf("%w: index", ErrTemplateUnsupported)
		}
		return indexValue(base, int(idx))
	case *exprSlice:
		base, err := e.evalExpr(n.base)
		if err != nil {
			return nil, err
		}
		var start, stop, step *int
		if n.start != nil {
			v, err := e.evalExpr(n.start)
			if err != nil {
				return nil, err
			}
			i, ok := intValue(v)
			if !ok {
				return nil, fmt.Errorf("%w: slice", ErrTemplateUnsupported)
			}
			ii := int(i)
			start = &ii
		}
		if n.stop != nil {
			v, err := e.evalExpr(n.stop)
			if err != nil {
				return nil, err
			}
			i, ok := intValue(v)
			if !ok {
				return nil, fmt.Errorf("%w: slice", ErrTemplateUnsupported)
			}
			ii := int(i)
			stop = &ii
		}
		if n.step != nil {
			v, err := e.evalExpr(n.step)
			if err != nil {
				return nil, err
			}
			i, ok := intValue(v)
			if !ok || i == 0 {
				return nil, fmt.Errorf("%w: slice", ErrTemplateUnsupported)
			}
			ii := int(i)
			step = &ii
		}
		return sliceValue(base, start, stop, step)
	case *exprCall:
		if attr, ok := n.target.(*exprAttr); ok {
			base, err := e.evalExpr(attr.base)
			if err != nil {
				return nil, err
			}
			args, kwargs, err := evalArgs(e, n.args, n.kwargs)
			if err != nil {
				return nil, err
			}
			return callMethod(base, attr.name, args, kwargs)
		}
		callee, err := e.evalExpr(n.target)
		if err != nil {
			return nil, err
		}
		args, kwargs, err := evalArgs(e, n.args, n.kwargs)
		if err != nil {
			return nil, err
		}
		return callBuiltin(callee, args, kwargs)
	case *exprFilter:
		base, err := e.evalExpr(n.base)
		if err != nil {
			return nil, err
		}
		args, kwargs, err := evalArgs(e, n.args, n.kwargs)
		if err != nil {
			return nil, err
		}
		return applyFilter(n.name, base, args, kwargs)
	case *exprTest:
		base, err := e.evalExpr(n.base)
		if err != nil {
			return nil, err
		}
		res := evalTest(n.name, base)
		if n.neg {
			res = !res
		}
		return res, nil
	case *exprTernary:
		cond, err := e.evalExpr(n.cond)
		if err != nil {
			return nil, err
		}
		if truthy(cond) {
			return e.evalExpr(n.thenExpr)
		}
		return e.evalExpr(n.elseExpr)
	}
	return nil, fmt.Errorf("%w: expression", ErrTemplateUnsupported)
}

func evalArgs(e *tplEval, args []tplExpr, kwargs map[string]tplExpr) ([]any, map[string]any, error) {
	vals := make([]any, 0, len(args))
	for _, a := range args {
		v, err := e.evalExpr(a)
		if err != nil {
			return nil, nil, err
		}
		vals = append(vals, v)
	}
	kw := make(map[string]any, len(kwargs))
	for k, a := range kwargs {
		v, err := e.evalExpr(a)
		if err != nil {
			return nil, nil, err
		}
		kw[k] = v
	}
	return vals, kw, nil
}

func evalBinary(op string, l, r any) (any, error) {
	switch op {
	case "+":
		if ls, ok := l.(string); ok {
			rs, ok := r.(string)
			if !ok {
				return nil, fmt.Errorf("%w: string concat", ErrTemplateUnsupported)
			}
			return ls + rs, nil
		}
		if li, ok := l.(int64); ok {
			ri, ok := r.(int64)
			if !ok {
				return nil, fmt.Errorf("%w: add", ErrTemplateUnsupported)
			}
			return li + ri, nil
		}
		if lf, ok := numberValue(l); ok {
			rf, ok := numberValue(r)
			if !ok {
				return nil, fmt.Errorf("%w: add", ErrTemplateUnsupported)
			}
			return lf + rf, nil
		}
		return nil, fmt.Errorf("%w: add", ErrTemplateUnsupported)
	case "-", "*", "/", "//", "%", "**":
		li, lok := l.(int64)
		ri, rok := r.(int64)
		if lok && rok && op != "/" && op != "**" {
			switch op {
			case "-":
				return li - ri, nil
			case "*":
				return li * ri, nil
			case "//":
				if ri == 0 {
					return nil, fmt.Errorf("%w: divide", ErrTemplateUnsupported)
				}
				return li / ri, nil
			case "%":
				if ri == 0 {
					return nil, fmt.Errorf("%w: modulo", ErrTemplateUnsupported)
				}
				return li % ri, nil
			}
		}
		lf, lok := numberValue(l)
		rf, rok := numberValue(r)
		if !lok || !rok {
			return nil, fmt.Errorf("%w: arithmetic", ErrTemplateUnsupported)
		}
		switch op {
		case "-":
			return lf - rf, nil
		case "*":
			return lf * rf, nil
		case "/":
			if rf == 0 {
				return nil, fmt.Errorf("%w: divide", ErrTemplateUnsupported)
			}
			return lf / rf, nil
		case "//":
			if rf == 0 {
				return nil, fmt.Errorf("%w: divide", ErrTemplateUnsupported)
			}
			return math.Floor(lf / rf), nil
		case "%":
			if rf == 0 {
				return nil, fmt.Errorf("%w: modulo", ErrTemplateUnsupported)
			}
			return math.Mod(lf, rf), nil
		case "**":
			return math.Pow(lf, rf), nil
		}
	case "~":
		return toString(l) + toString(r), nil
	case "==":
		return valuesEqual(l, r), nil
	case "!=":
		return !valuesEqual(l, r), nil
	case "<", "<=", ">", ">=":
		if li, ok := intValue(l); ok {
			if ri, ok := intValue(r); ok {
				switch op {
				case "<":
					return li < ri, nil
				case "<=":
					return li <= ri, nil
				case ">":
					return li > ri, nil
				case ">=":
					return li >= ri, nil
				}
			}
		}
		ls, lok := l.(string)
		rs, rok := r.(string)
		if !lok || !rok {
			return nil, fmt.Errorf("%w: compare", ErrTemplateUnsupported)
		}
		switch op {
		case "<":
			return ls < rs, nil
		case "<=":
			return ls <= rs, nil
		case ">":
			return ls > rs, nil
		case ">=":
			return ls >= rs, nil
		}
	case "in", "not in":
		found := false
		switch rv := r.(type) {
		case string:
			ls, ok := l.(string)
			if !ok {
				return nil, fmt.Errorf("%w: in", ErrTemplateUnsupported)
			}
			found = strings.Contains(rv, ls)
		case []any:
			for _, item := range rv {
				if valuesEqual(item, l) {
					found = true
					break
				}
			}
		case map[string]any:
			ls, ok := l.(string)
			if !ok {
				return nil, fmt.Errorf("%w: in", ErrTemplateUnsupported)
			}
			_, found = rv[ls]
		default:
			return nil, fmt.Errorf("%w: in", ErrTemplateUnsupported)
		}
		if op == "not in" {
			return !found, nil
		}
		return found, nil
	}
	return nil, fmt.Errorf("%w: operator", ErrTemplateUnsupported)
}

func indexValue(base any, idx int) (any, error) {
	switch b := base.(type) {
	case []any:
		if idx < 0 {
			idx += len(b)
		}
		if idx < 0 || idx >= len(b) {
			return undefinedVal, nil
		}
		return b[idx], nil
	case string:
		runes := []rune(b)
		if idx < 0 {
			idx += len(runes)
		}
		if idx < 0 || idx >= len(runes) {
			return undefinedVal, nil
		}
		return string(runes[idx]), nil
	case map[string]any:
		s, ok := idxToString(idx)
		if !ok {
			return undefinedVal, nil
		}
		if v, ok := b[s]; ok {
			return v, nil
		}
		return undefinedVal, nil
	case tplUndefined:
		return undefinedVal, nil
	default:
		return nil, fmt.Errorf("%w: index", ErrTemplateUnsupported)
	}
}

func idxToString(i int) (string, bool) { return strconv.Itoa(i), true }

func sliceValue(base any, start, stop, step *int) (any, error) {
	stepV := 1
	if step != nil {
		stepV = *step
	}
	if stepV == 0 {
		return nil, fmt.Errorf("%w: slice step", ErrTemplateUnsupported)
	}
	sliceIndices := func(n int) []int {
		var st, sp int
		if stepV > 0 {
			st, sp = 0, n
			if start != nil {
				st = *start
				if st < 0 {
					st += n
				}
			}
			if stop != nil {
				sp = *stop
				if sp < 0 {
					sp += n
				}
			}
			if st < 0 {
				st = 0
			}
			if st > n {
				st = n
			}
			if sp < 0 {
				sp = 0
			}
			if sp > n {
				sp = n
			}
		} else {
			st, sp = n-1, -1
			if start != nil {
				st = *start
				if st < 0 {
					st += n
				}
				if st < -1 {
					st = -1
				}
				if st >= n {
					st = n - 1
				}
			}
			if stop != nil {
				sp = *stop
				if sp < 0 {
					sp += n
				}
				if sp < -1 {
					sp = -1
				}
				if sp >= n {
					sp = n - 1
				}
			}
		}
		var idxs []int
		if stepV > 0 {
			for i := st; i < sp; i += stepV {
				idxs = append(idxs, i)
			}
		} else {
			for i := st; i > sp; i += stepV {
				idxs = append(idxs, i)
			}
		}
		return idxs
	}
	switch b := base.(type) {
	case []any:
		idxs := sliceIndices(len(b))
		out := make([]any, 0, len(idxs))
		for _, i := range idxs {
			out = append(out, b[i])
		}
		return out, nil
	case string:
		runes := []rune(b)
		idxs := sliceIndices(len(runes))
		var sb strings.Builder
		for _, i := range idxs {
			sb.WriteRune(runes[i])
		}
		return sb.String(), nil
	case tplUndefined:
		return []any{}, nil
	default:
		return nil, fmt.Errorf("%w: slice", ErrTemplateUnsupported)
	}
}

func callMethod(base any, name string, args []any, kwargs map[string]any) (any, error) {
	if len(kwargs) > 0 {
		return nil, fmt.Errorf("%w: method kwargs", ErrTemplateUnsupported)
	}
	switch b := base.(type) {
	case string:
		stringArg := func(i int) (string, error) {
			if i >= len(args) {
				return "", nil
			}
			s, ok := args[i].(string)
			if !ok {
				return "", fmt.Errorf("%w: string method arg", ErrTemplateUnsupported)
			}
			return s, nil
		}
		switch name {
		case "startswith", "endswith":
			if len(args) != 1 {
				return nil, fmt.Errorf("%w: string method", ErrTemplateUnsupported)
			}
			s, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: string method", ErrTemplateUnsupported)
			}
			if name == "startswith" {
				return strings.HasPrefix(b, s), nil
			}
			return strings.HasSuffix(b, s), nil
		case "split":
			if len(args) > 1 {
				return nil, fmt.Errorf("%w: split", ErrTemplateUnsupported)
			}
			var parts []string
			if len(args) == 0 {
				parts = strings.Fields(b)
			} else {
				sep, ok := args[0].(string)
				if !ok {
					return nil, fmt.Errorf("%w: split", ErrTemplateUnsupported)
				}
				if sep == "" {
					return nil, fmt.Errorf("%w: split", ErrTemplateUnsupported)
				}
				parts = strings.Split(b, sep)
			}
			out := make([]any, len(parts))
			for i, p := range parts {
				out[i] = p
			}
			return out, nil
		case "strip", "lstrip", "rstrip":
			if len(args) > 1 {
				return nil, fmt.Errorf("%w: strip", ErrTemplateUnsupported)
			}
			cutset := " \t\n\r\v\f"
			if len(args) == 1 {
				s, err := stringArg(0)
				if err != nil {
					return nil, err
				}
				cutset = s
			}
			switch name {
			case "strip":
				return strings.Trim(b, cutset), nil
			case "lstrip":
				return strings.TrimLeft(b, cutset), nil
			default:
				return strings.TrimRight(b, cutset), nil
			}
		case "lower":
			if len(args) != 0 {
				return nil, fmt.Errorf("%w: lower", ErrTemplateUnsupported)
			}
			return strings.ToLower(b), nil
		case "upper":
			if len(args) != 0 {
				return nil, fmt.Errorf("%w: upper", ErrTemplateUnsupported)
			}
			return strings.ToUpper(b), nil
		case "replace":
			if len(args) < 2 || len(args) > 3 {
				return nil, fmt.Errorf("%w: replace", ErrTemplateUnsupported)
			}
			oldS, ok1 := args[0].(string)
			newS, ok2 := args[1].(string)
			if !ok1 || !ok2 {
				return nil, fmt.Errorf("%w: replace", ErrTemplateUnsupported)
			}
			if len(args) == 2 {
				return strings.ReplaceAll(b, oldS, newS), nil
			}
			n, ok := intValue(args[2])
			if !ok {
				return nil, fmt.Errorf("%w: replace", ErrTemplateUnsupported)
			}
			return strings.Replace(b, oldS, newS, int(n)), nil
		}
	case map[string]any:
		if name == "get" {
			if len(args) < 1 || len(args) > 2 {
				return nil, fmt.Errorf("%w: get", ErrTemplateUnsupported)
			}
			key, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: get", ErrTemplateUnsupported)
			}
			if v, ok := b[key]; ok {
				return v, nil
			}
			if len(args) == 2 {
				return args[1], nil
			}
			return undefinedVal, nil
		}
	case tplUndefined:
		return undefinedVal, nil
	}
	return nil, fmt.Errorf("%w: method", ErrTemplateUnsupported)
}

func callBuiltin(callee any, args []any, kwargs map[string]any) (any, error) {
	b, ok := callee.(tplBuiltin)
	if !ok {
		return nil, fmt.Errorf("%w: call", ErrTemplateUnsupported)
	}
	switch b.name {
	case "namespace", "dict":
		if len(args) != 0 {
			return nil, fmt.Errorf("%w: namespace", ErrTemplateUnsupported)
		}
		out := make(map[string]any, len(kwargs))
		for k, v := range kwargs {
			out[k] = v
		}
		return out, nil
	case "range":
		var start, stop, step int64 = 0, 0, 1
		switch len(args) {
		case 1:
			v, ok := intValue(args[0])
			if !ok {
				return nil, fmt.Errorf("%w: range", ErrTemplateUnsupported)
			}
			stop = v
		case 2:
			a, ok1 := intValue(args[0])
			b, ok2 := intValue(args[1])
			if !ok1 || !ok2 {
				return nil, fmt.Errorf("%w: range", ErrTemplateUnsupported)
			}
			start, stop = a, b
		case 3:
			a, ok1 := intValue(args[0])
			b, ok2 := intValue(args[1])
			c, ok3 := intValue(args[2])
			if !ok1 || !ok2 || !ok3 || c == 0 {
				return nil, fmt.Errorf("%w: range", ErrTemplateUnsupported)
			}
			start, stop, step = a, b, c
		default:
			return nil, fmt.Errorf("%w: range", ErrTemplateUnsupported)
		}
		var out []any
		if step > 0 {
			for i := start; i < stop; i += step {
				if len(out) >= maxChatTemplateLoops {
					return nil, fmt.Errorf("%w: range size", ErrTemplateUnsupported)
				}
				out = append(out, i)
			}
		} else {
			for i := start; i > stop; i += step {
				if len(out) >= maxChatTemplateLoops {
					return nil, fmt.Errorf("%w: range size", ErrTemplateUnsupported)
				}
				out = append(out, i)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: builtin", ErrTemplateUnsupported)
}

func applyFilter(name string, base any, args []any, kwargs map[string]any) (any, error) {
	if len(kwargs) > 0 {
		return nil, fmt.Errorf("%w: filter kwargs", ErrTemplateUnsupported)
	}
	switch name {
	case "length":
		if len(args) != 0 {
			return nil, fmt.Errorf("%w: length", ErrTemplateUnsupported)
		}
		switch b := base.(type) {
		case string:
			return int64(utf8.RuneCountInString(b)), nil
		case []any:
			return int64(len(b)), nil
		case map[string]any:
			return int64(len(b)), nil
		case tplUndefined:
			return int64(0), nil
		default:
			return nil, fmt.Errorf("%w: length", ErrTemplateUnsupported)
		}
	case "tojson":
		if len(args) != 0 {
			return nil, fmt.Errorf("%w: tojson", ErrTemplateUnsupported)
		}
		if _, ok := base.(tplUndefined); ok {
			return "null", nil
		}
		raw, err := json.Marshal(base)
		if err != nil {
			return nil, fmt.Errorf("%w: tojson", ErrTemplateUnsupported)
		}
		return string(raw), nil
	case "string":
		return toString(base), nil
	case "lower":
		return strings.ToLower(toString(base)), nil
	case "upper":
		return strings.ToUpper(toString(base)), nil
	case "trim":
		return strings.TrimSpace(toString(base)), nil
	case "split":
		if len(args) > 1 {
			return nil, fmt.Errorf("%w: split", ErrTemplateUnsupported)
		}
		str := toString(base)
		var parts []string
		if len(args) == 0 {
			parts = strings.Fields(str)
		} else {
			sep, ok := args[0].(string)
			if !ok || sep == "" {
				return nil, fmt.Errorf("%w: split", ErrTemplateUnsupported)
			}
			parts = strings.Split(str, sep)
		}
		out := make([]any, len(parts))
		for i, part := range parts {
			out[i] = part
		}
		return out, nil
	case "first", "last":
		if len(args) != 0 {
			return nil, fmt.Errorf("%w: %s", ErrTemplateUnsupported, name)
		}
		list, ok := base.([]any)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrTemplateUnsupported, name)
		}
		if len(list) == 0 {
			return undefinedVal, nil
		}
		if name == "first" {
			return list[0], nil
		}
		return list[len(list)-1], nil
	case "list":
		switch b := base.(type) {
		case []any:
			return b, nil
		case string:
			runes := []rune(b)
			out := make([]any, len(runes))
			for i, r := range runes {
				out[i] = string(r)
			}
			return out, nil
		default:
			return nil, fmt.Errorf("%w: list", ErrTemplateUnsupported)
		}
	case "join":
		sep := ""
		if len(args) > 1 {
			return nil, fmt.Errorf("%w: join", ErrTemplateUnsupported)
		}
		if len(args) == 1 {
			s, ok := args[0].(string)
			if !ok {
				return nil, fmt.Errorf("%w: join", ErrTemplateUnsupported)
			}
			sep = s
		}
		list, ok := base.([]any)
		if !ok {
			return nil, fmt.Errorf("%w: join", ErrTemplateUnsupported)
		}
		parts := make([]string, len(list))
		for i, item := range list {
			parts[i] = toString(item)
		}
		return strings.Join(parts, sep), nil
	}
	return nil, fmt.Errorf("%w: filter %s", ErrTemplateUnsupported, name)
}

func evalTest(name string, base any) bool {
	switch name {
	case "defined":
		_, undef := base.(tplUndefined)
		return !undef
	case "undefined":
		_, undef := base.(tplUndefined)
		return undef
	case "string":
		_, ok := base.(string)
		return ok
	case "number":
		_, ok := numberValue(base)
		return ok
	case "mapping":
		_, ok := base.(map[string]any)
		return ok
	case "sequence":
		switch base.(type) {
		case []any, string:
			return true
		}
		return false
	case "iterable":
		switch base.(type) {
		case []any, string, map[string]any:
			return true
		}
		return false
	case "true":
		b, ok := base.(bool)
		return ok && b
	case "false":
		b, ok := base.(bool)
		return ok && !b
	case "none":
		return base == nil
	}
	return false
}

func (e *tplEval) renderNodes(nodes []tplNode) error {
	for _, node := range nodes {
		if err := e.step(); err != nil {
			return err
		}
		switch n := node.(type) {
		case *tplTextNode:
			if e.out.Len()+len(n.text) > maxChatTemplateOutput {
				return fmt.Errorf("%w: output size", ErrInvalidText)
			}
			e.out.WriteString(n.text)
		case *tplExprNode:
			v, err := e.evalExpr(n.expr)
			if err != nil {
				return err
			}
			s := toString(v)
			if e.out.Len()+len(s) > maxChatTemplateOutput {
				return fmt.Errorf("%w: output size", ErrInvalidText)
			}
			e.out.WriteString(s)
		case *tplSetNode:
			v, err := e.evalExpr(n.expr)
			if err != nil {
				return err
			}
			if len(n.target) == 1 {
				e.setLocal(n.target[0], v)
			} else {
				base := e.lookup(n.target[0])
				m, ok := base.(map[string]any)
				if !ok {
					return fmt.Errorf("%w: set attribute", ErrTemplateUnsupported)
				}
				m[n.target[1]] = v
			}
		case *tplIfNode:
			done := false
			for _, br := range n.branches {
				v, err := e.evalExpr(br.cond)
				if err != nil {
					return err
				}
				if truthy(v) {
					if err := e.renderNodes(br.body); err != nil {
						return err
					}
					done = true
					break
				}
			}
			if !done {
				if err := e.renderNodes(n.elseBody); err != nil {
					return err
				}
			}
		case *tplForNode:
			val, err := e.evalExpr(n.iter)
			if err != nil {
				return err
			}
			items := iterItems(val)
			if len(items) > maxChatTemplateLoops {
				return fmt.Errorf("%w: loop size", ErrTemplateUnsupported)
			}
			if len(items) == 0 {
				if err := e.renderNodes(n.elseBody); err != nil {
					return err
				}
				continue
			}
			length := len(items)
			for i, item := range items {
				loop := &tplLoop{
					index: i + 1, index0: i, length: length,
					first: i == 0, last: i == length-1,
					revindex: length - i, revindex0: length - i - 1,
				}
				e.scopes = append(e.scopes, map[string]any{n.varName: item, "loop": loop})
				err := e.renderNodes(n.body)
				e.scopes = e.scopes[:len(e.scopes)-1]
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func iterItems(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case string:
		runes := []rune(x)
		out := make([]any, len(runes))
		for i, r := range runes {
			out[i] = string(r)
		}
		return out
	case map[string]any:
		// Deterministic iteration for template maps (keys sorted).
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		// simple insertion sort avoids importing sort solely for rare map loops
		for i := 1; i < len(keys); i++ {
			for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
				keys[j], keys[j-1] = keys[j-1], keys[j]
			}
		}
		out := make([]any, len(keys))
		for i, k := range keys {
			out[i] = k
		}
		return out
	default:
		return nil
	}
}

func (t *chatTemplate) render(messages []ChatMessage, opts ChatOptions) (string, error) {
	if t == nil {
		return "", ErrTemplateUnsupported
	}
	msgs := make([]any, 0, len(messages))
	for _, m := range messages {
		msgs = append(msgs, map[string]any{"role": m.Role, "content": m.Content})
	}
	scope := map[string]any{
		"messages":              msgs,
		"tools":                 nil,
		"add_generation_prompt": opts.AddGenerationPrompt,
	}
	if opts.EnableThinking != nil {
		scope["enable_thinking"] = *opts.EnableThinking
	}
	e := &tplEval{scopes: []map[string]any{scope}}
	if err := e.renderNodes(t.nodes); err != nil {
		return "", err
	}
	return e.out.String(), nil
}
