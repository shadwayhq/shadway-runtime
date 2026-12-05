package recipe

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Expression limits. They bound parsing and evaluation so a mapping can never
// consume unbounded memory or time, whatever a builder or a model writes.
const (
	// MaxExprLen caps the source length of one expression.
	MaxExprLen = 4096
	// maxExprDepth caps nesting (parentheses, calls, operators).
	maxExprDepth = 48
	// maxTextLen caps any text an expression produces.
	maxTextLen = 1 << 20
	// maxListLen caps any list an expression walks or produces.
	maxListLen = 10000
)

// ExprError is a problem with one expression, in plain language. Pos is the
// byte offset the problem starts at, or -1 when it concerns the whole
// expression.
type ExprError struct {
	Pos     int
	Message string
}

func (e *ExprError) Error() string {
	if e.Pos < 0 {
		return e.Message
	}
	return fmt.Sprintf("%s (at character %d)", e.Message, e.Pos+1)
}

func exprErrorf(pos int, format string, args ...any) *ExprError {
	return &ExprError{Pos: pos, Message: fmt.Sprintf(format, args...)}
}

// Expr is a parsed expression. It is immutable and safe for concurrent use.
type Expr struct {
	src  string
	root exprNode
}

// Source returns the expression as written.
func (e Expr) Source() string { return e.src }

// Refs returns every node reference the expression makes, as dotted paths in
// source order (duplicates removed). Validation uses it to check that each
// reference names an upstream node.
func (e Expr) Refs() [][]string {
	var out [][]string
	seen := map[string]bool{}
	walkExpr(e.root, func(n exprNode) {
		if r, ok := n.(*refNode); ok {
			key := strings.Join(r.path, ".")
			if !seen[key] {
				seen[key] = true
				out = append(out, append([]string(nil), r.path...))
			}
		}
	})
	return out
}

// ParseExpr parses one expression. The grammar, lowest precedence first:
//
//	or          and-expr ("or" and-expr)*
//	and         not-expr ("and" not-expr)*
//	not         "not" not-expr | comparison
//	comparison  concat (("=" | "==" | "!=" | "<>" | "<" | "<=" | ">" | ">=") concat)?
//	concat      additive ("&" additive)*
//	additive    term (("+" | "-") term)*
//	term        unary (("*" | "/" | "%") unary)*
//	unary       "-" unary | primary
//	primary     number | string | true | false | null | call | ref | "(" or ")"
//	call        name "(" (or ("," or)*)? ")"
//	ref         name ("." name)*
//
// A leading "=" (spreadsheet habit) is accepted and ignored.
func ParseExpr(src string) (Expr, error) {
	if len(src) > MaxExprLen {
		return Expr{}, exprErrorf(-1, "This formula is too long (the limit is %d characters).", MaxExprLen)
	}
	trimmed := strings.TrimSpace(src)
	offset := len(src) - len(strings.TrimLeft(src, " \t\r\n"))
	if strings.HasPrefix(trimmed, "=") && !strings.HasPrefix(trimmed, "==") {
		trimmed = trimmed[1:]
		offset++
	}
	if strings.TrimSpace(trimmed) == "" {
		return Expr{}, exprErrorf(-1, "The formula is empty.")
	}
	toks, err := lex(trimmed, offset)
	if err != nil {
		return Expr{}, err
	}
	p := &parser{toks: toks}
	root, err := p.parseOr(0)
	if err != nil {
		return Expr{}, err
	}
	if t := p.peek(); t.kind != tokEOF {
		return Expr{}, exprErrorf(t.pos, "Unexpected %q.", t.text)
	}
	return Expr{src: src, root: root}, nil
}

// TypeEnv resolves a reference path to its type during checking. ok is false
// when the path names nothing the expression may see.
type TypeEnv interface {
	LookupType(path []string) (FieldType, bool)
}

// ValueEnv resolves a reference path to its value during evaluation. A path
// the firing never produced (a skipped branch) resolves to nil.
type ValueEnv interface {
	LookupValue(path []string) any
}

// Check type-checks the expression against env and returns its result type.
func (e Expr) Check(env TypeEnv) (FieldType, error) {
	return checkNode(e.root, env)
}

// Eval evaluates the expression against env. Evaluation is pure and bounded:
// the same values always give the same result.
func (e Expr) Eval(env ValueEnv) (any, error) {
	return evalNode(e.root, env)
}

// ── lexer ────────────────────────────────────────────────────────────────────

type tokKind int

const (
	tokEOF tokKind = iota + 1
	tokNumber
	tokString
	tokIdent
	tokOp
	tokLParen
	tokRParen
	tokComma
	tokDot
)

type token struct {
	kind tokKind
	text string
	num  float64
	pos  int
}

// lex splits src into tokens. offset maps positions back to the original
// source so errors point at what the person typed.
func lex(src string, offset int) ([]token, error) {
	var toks []token
	i := 0
	for i < len(src) {
		r, size := utf8.DecodeRuneInString(src[i:])
		pos := i + offset
		switch {
		case unicode.IsSpace(r):
			i += size
		case r == '"' || r == '\'':
			s, n, err := lexString(src[i:], r, pos)
			if err != nil {
				return nil, err
			}
			toks = append(toks, token{kind: tokString, text: s, pos: pos})
			i += n
		case r >= '0' && r <= '9':
			j := i
			for j < len(src) && (src[j] >= '0' && src[j] <= '9' || src[j] == '.') {
				j++
			}
			num, err := strconv.ParseFloat(src[i:j], 64)
			if err != nil {
				return nil, exprErrorf(pos, "%q is not a number.", src[i:j])
			}
			toks = append(toks, token{kind: tokNumber, text: src[i:j], num: num, pos: pos})
			i = j
		case r == '_' || unicode.IsLetter(r):
			j := i
			for j < len(src) {
				c, n := utf8.DecodeRuneInString(src[j:])
				if c != '_' && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
					break
				}
				j += n
			}
			toks = append(toks, token{kind: tokIdent, text: src[i:j], pos: pos})
			i = j
		case r == '(':
			toks = append(toks, token{kind: tokLParen, text: "(", pos: pos})
			i++
		case r == ')':
			toks = append(toks, token{kind: tokRParen, text: ")", pos: pos})
			i++
		case r == ',':
			toks = append(toks, token{kind: tokComma, text: ",", pos: pos})
			i++
		case r == '.':
			toks = append(toks, token{kind: tokDot, text: ".", pos: pos})
			i++
		default:
			op := lexOp(src[i:])
			if op == "" {
				return nil, exprErrorf(pos, "%q is not allowed in a formula.", string(r))
			}
			toks = append(toks, token{kind: tokOp, text: op, pos: pos})
			i += len(op)
		}
	}
	return append(toks, token{kind: tokEOF, text: "end of formula", pos: len(src) + offset}), nil
}

// lexOp matches the longest operator at the start of s.
func lexOp(s string) string {
	for _, op := range []string{"==", "!=", "<>", "<=", ">=", "+", "-", "*", "/", "%", "&", "=", "<", ">"} {
		if strings.HasPrefix(s, op) {
			return op
		}
	}
	return ""
}

// lexString reads a quoted string starting at s[0] and returns its value and
// the number of bytes consumed. Backslash escapes the quote, the backslash,
// and n/t.
func lexString(s string, quote rune, pos int) (string, int, error) {
	var b strings.Builder
	i := 1
	for i < len(s) {
		c := s[i]
		switch {
		case rune(c) == quote:
			return b.String(), i + 1, nil
		case c == '\\' && i+1 < len(s):
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			default:
				b.WriteByte(s[i+1])
			}
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	return "", 0, exprErrorf(pos, "This text is missing its closing quote.")
}

// ── parser ───────────────────────────────────────────────────────────────────

type exprNode interface{ position() int }

type litNode struct {
	pos int
	val any
}

type refNode struct {
	pos  int
	path []string
}

type unaryNode struct {
	pos int
	op  string
	x   exprNode
}

type binaryNode struct {
	pos  int
	op   string
	l, r exprNode
}

type callNode struct {
	pos  int
	name string
	args []exprNode
}

func (n *litNode) position() int    { return n.pos }
func (n *refNode) position() int    { return n.pos }
func (n *unaryNode) position() int  { return n.pos }
func (n *binaryNode) position() int { return n.pos }
func (n *callNode) position() int   { return n.pos }

func walkExpr(n exprNode, fn func(exprNode)) {
	fn(n)
	switch n := n.(type) {
	case *unaryNode:
		walkExpr(n.x, fn)
	case *binaryNode:
		walkExpr(n.l, fn)
		walkExpr(n.r, fn)
	case *callNode:
		for _, a := range n.args {
			walkExpr(a, fn)
		}
	}
}

type parser struct {
	toks []token
	i    int
}

func (p *parser) peek() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tokEOF {
		p.i++
	}
	return t
}

func (p *parser) keyword(word string) bool {
	t := p.peek()
	return t.kind == tokIdent && strings.EqualFold(t.text, word)
}

func (p *parser) guard(depth int) error {
	if depth > maxExprDepth {
		return exprErrorf(p.peek().pos, "This formula is nested too deeply.")
	}
	return nil
}

func (p *parser) parseOr(depth int) (exprNode, error) {
	if err := p.guard(depth); err != nil {
		return nil, err
	}
	l, err := p.parseAnd(depth + 1)
	if err != nil {
		return nil, err
	}
	for p.keyword("or") {
		t := p.next()
		r, err := p.parseAnd(depth + 1)
		if err != nil {
			return nil, err
		}
		l = &binaryNode{pos: t.pos, op: "or", l: l, r: r}
	}
	return l, nil
}

func (p *parser) parseAnd(depth int) (exprNode, error) {
	l, err := p.parseNot(depth + 1)
	if err != nil {
		return nil, err
	}
	for p.keyword("and") {
		t := p.next()
		r, err := p.parseNot(depth + 1)
		if err != nil {
			return nil, err
		}
		l = &binaryNode{pos: t.pos, op: "and", l: l, r: r}
	}
	return l, nil
}

func (p *parser) parseNot(depth int) (exprNode, error) {
	if err := p.guard(depth); err != nil {
		return nil, err
	}
	if p.keyword("not") {
		t := p.next()
		x, err := p.parseNot(depth + 1)
		if err != nil {
			return nil, err
		}
		return &unaryNode{pos: t.pos, op: "not", x: x}, nil
	}
	return p.parseComparison(depth + 1)
}

func (p *parser) parseComparison(depth int) (exprNode, error) {
	l, err := p.parseConcat(depth + 1)
	if err != nil {
		return nil, err
	}
	t := p.peek()
	if t.kind != tokOp {
		return l, nil
	}
	op := t.text
	switch op {
	case "=", "==":
		op = "="
	case "<>", "!=":
		op = "!="
	case "<", "<=", ">", ">=":
	default:
		return l, nil
	}
	p.next()
	r, err := p.parseConcat(depth + 1)
	if err != nil {
		return nil, err
	}
	if n := p.peek(); n.kind == tokOp && isComparison(n.text) {
		return nil, exprErrorf(n.pos, "Compare two values at a time; use \"and\" to join comparisons.")
	}
	return &binaryNode{pos: t.pos, op: op, l: l, r: r}, nil
}

func isComparison(op string) bool {
	switch op {
	case "=", "==", "!=", "<>", "<", "<=", ">", ">=":
		return true
	default:
		return false
	}
}

func (p *parser) parseConcat(depth int) (exprNode, error) {
	l, err := p.parseAdditive(depth + 1)
	if err != nil {
		return nil, err
	}
	for t := p.peek(); t.kind == tokOp && t.text == "&"; t = p.peek() {
		p.next()
		r, err := p.parseAdditive(depth + 1)
		if err != nil {
			return nil, err
		}
		l = &binaryNode{pos: t.pos, op: "&", l: l, r: r}
	}
	return l, nil
}

func (p *parser) parseAdditive(depth int) (exprNode, error) {
	l, err := p.parseTerm(depth + 1)
	if err != nil {
		return nil, err
	}
	for t := p.peek(); t.kind == tokOp && (t.text == "+" || t.text == "-"); t = p.peek() {
		p.next()
		r, err := p.parseTerm(depth + 1)
		if err != nil {
			return nil, err
		}
		l = &binaryNode{pos: t.pos, op: t.text, l: l, r: r}
	}
	return l, nil
}

func (p *parser) parseTerm(depth int) (exprNode, error) {
	l, err := p.parseUnary(depth + 1)
	if err != nil {
		return nil, err
	}
	for t := p.peek(); t.kind == tokOp && (t.text == "*" || t.text == "/" || t.text == "%"); t = p.peek() {
		p.next()
		r, err := p.parseUnary(depth + 1)
		if err != nil {
			return nil, err
		}
		l = &binaryNode{pos: t.pos, op: t.text, l: l, r: r}
	}
	return l, nil
}

func (p *parser) parseUnary(depth int) (exprNode, error) {
	if err := p.guard(depth); err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind == tokOp && t.text == "-" {
		p.next()
		x, err := p.parseUnary(depth + 1)
		if err != nil {
			return nil, err
		}
		return &unaryNode{pos: t.pos, op: "-", x: x}, nil
	}
	return p.parsePrimary(depth + 1)
}

func (p *parser) parsePrimary(depth int) (exprNode, error) {
	t := p.next()
	switch t.kind {
	case tokNumber:
		return &litNode{pos: t.pos, val: t.num}, nil
	case tokString:
		return &litNode{pos: t.pos, val: t.text}, nil
	case tokLParen:
		x, err := p.parseOr(depth + 1)
		if err != nil {
			return nil, err
		}
		if c := p.next(); c.kind != tokRParen {
			return nil, exprErrorf(c.pos, "A closing parenthesis is missing.")
		}
		return x, nil
	case tokIdent:
		switch strings.ToLower(t.text) {
		case "true":
			return &litNode{pos: t.pos, val: true}, nil
		case "false":
			return &litNode{pos: t.pos, val: false}, nil
		case "null":
			return &litNode{pos: t.pos, val: nil}, nil
		case "and", "or", "not":
			return nil, exprErrorf(t.pos, "%q needs a value before and after it.", t.text)
		}
		if p.peek().kind == tokLParen {
			return p.parseCall(t, depth)
		}
		path := []string{t.text}
		for p.peek().kind == tokDot {
			p.next()
			n := p.next()
			if n.kind != tokIdent {
				return nil, exprErrorf(n.pos, "A field name must follow the dot.")
			}
			path = append(path, n.text)
		}
		return &refNode{pos: t.pos, path: path}, nil
	case tokEOF:
		return nil, exprErrorf(t.pos, "The formula ends too early.")
	default:
		return nil, exprErrorf(t.pos, "Unexpected %q.", t.text)
	}
}

func (p *parser) parseCall(name token, depth int) (exprNode, error) {
	p.next() // (
	call := &callNode{pos: name.pos, name: strings.ToLower(name.text)}
	if p.peek().kind == tokRParen {
		p.next()
		return call, nil
	}
	for {
		arg, err := p.parseOr(depth + 1)
		if err != nil {
			return nil, err
		}
		call.args = append(call.args, arg)
		switch t := p.next(); t.kind {
		case tokComma:
			continue
		case tokRParen:
			return call, nil
		default:
			return nil, exprErrorf(t.pos, "Expected a comma or a closing parenthesis in %s(...).", name.text)
		}
	}
}

// ── checking ─────────────────────────────────────────────────────────────────

func checkNode(n exprNode, env TypeEnv) (FieldType, error) {
	switch n := n.(type) {
	case *litNode:
		return typeOfValue(n.val), nil
	case *refNode:
		if env == nil {
			return "", exprErrorf(n.pos, "%q is not available here.", strings.Join(n.path, "."))
		}
		t, ok := env.LookupType(n.path)
		if !ok {
			return "", exprErrorf(n.pos, "%q does not name a value from an earlier step.", strings.Join(n.path, "."))
		}
		return t, nil
	case *unaryNode:
		t, err := checkNode(n.x, env)
		if err != nil {
			return "", err
		}
		if n.op == "not" {
			if !TypeBoolean.Accepts(t) {
				return "", exprErrorf(n.pos, "\"not\" needs yes/no, but got %s.", t.label())
			}
			return TypeBoolean, nil
		}
		if !TypeNumber.Accepts(t) {
			return "", exprErrorf(n.pos, "A minus sign needs a number, but got %s.", t.label())
		}
		return TypeNumber, nil
	case *binaryNode:
		return checkBinary(n, env)
	case *callNode:
		fn, ok := functions[n.name]
		if !ok {
			return "", exprErrorf(n.pos, "%s() is not a formula function.", n.name)
		}
		if len(n.args) < fn.minArgs || (fn.maxArgs >= 0 && len(n.args) > fn.maxArgs) {
			return "", exprErrorf(n.pos, "%s() takes %s.", n.name, fn.arity())
		}
		args := make([]FieldType, len(n.args))
		for i, a := range n.args {
			t, err := checkNode(a, env)
			if err != nil {
				return "", err
			}
			args[i] = t
		}
		t, msg := fn.check(args)
		if msg != "" {
			return "", exprErrorf(n.pos, "%s() %s.", n.name, msg)
		}
		return t, nil
	default:
		return "", exprErrorf(-1, "The formula could not be read.")
	}
}

func checkBinary(n *binaryNode, env TypeEnv) (FieldType, error) {
	l, err := checkNode(n.l, env)
	if err != nil {
		return "", err
	}
	r, err := checkNode(n.r, env)
	if err != nil {
		return "", err
	}
	switch n.op {
	case "and", "or":
		if !TypeBoolean.Accepts(l) || !TypeBoolean.Accepts(r) {
			return "", exprErrorf(n.pos, "%q joins two yes/no values, but got %s and %s.", n.op, l.label(), r.label())
		}
		return TypeBoolean, nil
	case "&":
		if l == TypeList || l == TypeRecord || r == TypeList || r == TypeRecord {
			return "", exprErrorf(n.pos, "\"&\" joins text, but got %s and %s.", l.label(), r.label())
		}
		return TypeText, nil
	case "+", "-", "*", "/", "%":
		if !TypeNumber.Accepts(l) || !TypeNumber.Accepts(r) {
			hint := ""
			if n.op == "+" && (l == TypeText || r == TypeText) {
				hint = " Use \"&\" to join text."
			}
			return "", exprErrorf(n.pos, "%q needs two numbers, but got %s and %s.%s", n.op, l.label(), r.label(), hint)
		}
		return TypeNumber, nil
	case "=", "!=":
		if !comparable(l, r) {
			return "", exprErrorf(n.pos, "%s cannot be compared with %s.", capitalize(l.label()), r.label())
		}
		return TypeBoolean, nil
	case "<", "<=", ">", ">=":
		if !ordered(l) || !ordered(r) || !comparable(l, r) {
			return "", exprErrorf(n.pos, "%q compares numbers, dates, or text of the same kind, but got %s and %s.", n.op, l.label(), r.label())
		}
		return TypeBoolean, nil
	default:
		return "", exprErrorf(n.pos, "Unknown operator %q.", n.op)
	}
}

func comparable(l, r FieldType) bool {
	if l == TypeAny || r == TypeAny || l == TypeNull || r == TypeNull || l == r {
		return true
	}
	return (l == TypeDate && r == TypeText) || (l == TypeText && r == TypeDate)
}

func ordered(t FieldType) bool {
	switch t {
	case TypeNumber, TypeText, TypeDate, TypeAny, TypeNull:
		return true
	default:
		return false
	}
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// ── evaluation ───────────────────────────────────────────────────────────────

// ErrEval is wrapped by every runtime evaluation failure, so a caller maps it to
// the closed bad_input outcome without inspecting messages.
var ErrEval = errors.New("recipe: formula could not be evaluated")

func evalErrorf(pos int, format string, args ...any) error {
	return fmt.Errorf("%w: %w", ErrEval, exprErrorf(pos, format, args...))
}

func evalNode(n exprNode, env ValueEnv) (any, error) {
	switch n := n.(type) {
	case *litNode:
		return n.val, nil
	case *refNode:
		if env == nil {
			return nil, nil
		}
		return normalize(env.LookupValue(n.path)), nil
	case *unaryNode:
		x, err := evalNode(n.x, env)
		if err != nil {
			return nil, err
		}
		if n.op == "not" {
			b, ok := x.(bool)
			if !ok && x != nil {
				return nil, evalErrorf(n.pos, "\"not\" needs yes/no.")
			}
			return !b, nil
		}
		f, ok := toNumber(x)
		if !ok {
			if x == nil {
				return nil, nil
			}
			return nil, evalErrorf(n.pos, "A minus sign needs a number.")
		}
		return -f, nil
	case *binaryNode:
		return evalBinary(n, env)
	case *callNode:
		fn := functions[n.name]
		args := make([]any, len(n.args))
		for i, a := range n.args {
			v, err := evalNode(a, env)
			if err != nil {
				return nil, err
			}
			args[i] = v
		}
		v, err := fn.eval(args)
		if err != nil {
			return nil, evalErrorf(n.pos, "%s(): %s", n.name, err.Error())
		}
		return v, nil
	default:
		return nil, evalErrorf(-1, "The formula could not be read.")
	}
}

func evalBinary(n *binaryNode, env ValueEnv) (any, error) {
	l, err := evalNode(n.l, env)
	if err != nil {
		return nil, err
	}
	// and/or short-circuit on the left value, so a guard like
	// "x != null and x > 3" never evaluates the right side on empty.
	switch n.op {
	case "and":
		if b, _ := l.(bool); !b {
			return false, nil
		}
	case "or":
		if b, _ := l.(bool); b {
			return true, nil
		}
	}
	r, err := evalNode(n.r, env)
	if err != nil {
		return nil, err
	}
	switch n.op {
	case "and", "or":
		b, _ := r.(bool)
		return b, nil
	case "&":
		s := renderText(l) + renderText(r)
		if len(s) > maxTextLen {
			return nil, evalErrorf(n.pos, "The joined text is too long.")
		}
		return s, nil
	case "+", "-", "*", "/", "%":
		if l == nil || r == nil {
			return nil, nil
		}
		a, okA := toNumber(l)
		b, okB := toNumber(r)
		if !okA || !okB {
			return nil, evalErrorf(n.pos, "%q needs two numbers.", n.op)
		}
		return arith(n, a, b)
	case "=":
		return equalValues(l, r), nil
	case "!=":
		return !equalValues(l, r), nil
	default:
		if l == nil || r == nil {
			return false, nil
		}
		c, ok := compareValues(l, r)
		if !ok {
			return nil, evalErrorf(n.pos, "These values cannot be compared.")
		}
		switch n.op {
		case "<":
			return c < 0, nil
		case "<=":
			return c <= 0, nil
		case ">":
			return c > 0, nil
		default:
			return c >= 0, nil
		}
	}
}

func arith(n *binaryNode, a, b float64) (any, error) {
	var out float64
	switch n.op {
	case "+":
		out = a + b
	case "-":
		out = a - b
	case "*":
		out = a * b
	case "/":
		if b == 0 {
			return nil, evalErrorf(n.pos, "Division by zero.")
		}
		out = a / b
	default:
		if b == 0 {
			return nil, evalErrorf(n.pos, "Division by zero.")
		}
		out = math.Mod(a, b)
	}
	if math.IsInf(out, 0) || math.IsNaN(out) {
		return nil, evalErrorf(n.pos, "The result is not a finite number.")
	}
	return out, nil
}

// normalize widens Go numeric kinds to float64 so every comparison and
// arithmetic path sees one numeric representation.
func normalize(v any) any {
	if f, ok := toNumber(v); ok {
		return f
	}
	return v
}

func equalValues(l, r any) bool {
	l, r = normalize(l), normalize(r)
	if l == nil || r == nil {
		return l == nil && r == nil
	}
	if c, ok := compareValues(l, r); ok {
		return c == 0
	}
	switch lv := l.(type) {
	case bool:
		rv, ok := r.(bool)
		return ok && lv == rv
	default:
		return false
	}
}

// compareValues orders two scalars of the same kind. Text compares
// case-insensitively, the way a spreadsheet filter does.
func compareValues(l, r any) (int, bool) {
	if a, ok := toNumber(l); ok {
		b, ok := toNumber(r)
		if !ok {
			return 0, false
		}
		switch {
		case a < b:
			return -1, true
		case a > b:
			return 1, true
		default:
			return 0, true
		}
	}
	ls, okL := l.(string)
	rs, okR := r.(string)
	if okL && okR {
		return strings.Compare(strings.ToLower(ls), strings.ToLower(rs)), true
	}
	return 0, false
}

// Equal reports whether two runtime values are equal the way a formula's "="
// compares them: numbers by value, text case-insensitively, empty only to
// empty. A Verify step compares an observed value to its expectation with it.
func Equal(a, b any) bool { return equalValues(a, b) }
