// SPDX-License-Identifier: GPL-3.0-or-later

// Package expression evaluates the conditions people write about the works of
// their library, such as `unread > 0 && !started`. The language is a small
// part of expr-lang's, and public API: docs/expressions.md describes it.
//
// An expression is untrusted input. Only what is listed here is let through to
// expr-lang, and whatever could fail while it runs is refused before that.
package expression

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/conf"
	"github.com/expr-lang/expr/file"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/parser/lexer"
	"github.com/expr-lang/expr/vm"
)

// Limits of an expression.
const (
	MaxLength = 500 // characters
	MaxNodes  = 200 // names, values and operators
	MaxDays   = 3650
	// maxPattern is how large the patterns of `matches` may be together, in
	// steps of the regexp package: matching takes that many for each character.
	maxPattern = 1000
	memory     = 100_000
)

// MaxTime is how long one evaluation over a library may take.
var MaxTime = 2 * time.Second

// Error is what is wrong with an expression, for the person who wrote it. It
// never says anything about a work.
type Error struct {
	Message string `json:"message"`
	// Position is the character it is about, from 1; 0 when it is about the
	// whole expression.
	Position int `json:"position,omitempty"`
}

func (e *Error) Error() string {
	if e.Position == 0 {
		return "expression: " + e.Message
	}
	return fmt.Sprintf("expression: %s (character %d)", e.Message, e.Position)
}

// Expression is a checked expression. It may be used by several goroutines.
type Expression struct {
	program *vm.Program
	uses    map[string]bool
}

// Uses reports whether the expression names one of these fields or functions.
// The others needn't be filled in for Filter.
func (e *Expression) Uses(names ...string) bool {
	return slices.ContainsFunc(names, func(n string) bool { return e.uses[n] })
}

// Blank reports whether s holds no expression at all.
func Blank(s string) bool { return strings.TrimSpace(s) == "" }

// Compile checks an expression. Any error is an *Error.
func Compile(source string) (e *Expression, err error) {
	defer func() {
		// expr-lang puts an early end behind the last character.
		var bad *Error
		if errors.As(err, &bad) {
			bad.Position = min(bad.Position, utf8.RuneCountInString(source))
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			e, err = nil, &Error{Message: "this expression can't be used"}
		}
	}()
	if Blank(source) {
		return nil, &Error{Message: "write a condition, such as unread > 0"}
	}
	if utf8.RuneCountInString(source) > MaxLength {
		return nil, &Error{Message: fmt.Sprintf("at most %d characters", MaxLength)}
	}
	if err := checkTokens(source); err != nil {
		return nil, err
	}
	opts := []expr.Option{expr.Env(&env{}), expr.DisableAllBuiltins(), expr.MaxNodes(MaxNodes), expr.AsBool(), expr.Optimize(false)}
	cfg := conf.CreateNew()
	for _, o := range opts {
		o(cfg)
	}
	tree, err := parser.ParseWithConfig(source, cfg)
	if err != nil {
		return nil, translate(err)
	}
	c := checker{uses: map[string]bool{}}
	k, err := c.kind(tree.Node)
	if err != nil {
		return nil, err
	}
	if k != truth {
		return nil, &Error{Message: "this gives " + k.String() + ", not true or false; compare it with something, such as unread > 0"}
	}
	p, err := expr.Compile(source, opts...)
	if err != nil {
		return nil, translate(err)
	}
	return &Expression{program: p, uses: c.uses}, nil
}

// Filter returns the works for which the expression is true, in their order.
// Any error is an *Error.
func (e *Expression) Filter(works []Work, now time.Time) (out []Work, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, &Error{Message: "this expression failed while running"}
		}
	}()
	v, set := newEnv(now)
	m := vm.VM{MemoryBudget: memory}
	end := time.Now().Add(MaxTime)
	out = []Work{}
	for i := range works {
		set(&works[i])
		res, err := m.Run(e.program, v)
		if err != nil {
			return nil, &Error{Message: "this expression failed while running"}
		}
		if res == true {
			out = append(out, works[i])
		}
		if time.Now().After(end) {
			return nil, &Error{Message: "this expression takes too long; make it simpler, above all its patterns"}
		}
	}
	return out, nil
}

// operators are those the language has. expr-lang knows more.
var operators = []string{
	"&&", "||", "!", "and", "or", "not", "==", "!=", "<", "<=", ">", ">=", "in", "contains", "startsWith", "endsWith", "matches",
	"+", "-", "*", ",",
}

// instead says what to write in place of something the language doesn't have.
var instead = map[string]string{
	"=": "use == to compare",
	"&": "use && for \"and\"",
	"|": "use || for \"or\"",
	"?": "conditions with ? aren't available; combine them with && and ||",
	"/": "division isn't available; multiply the other side, as in unread * 2 > chapters",
}

func checkTokens(source string) error {
	tokens, err := lexer.Lex(file.NewSource(source))
	if err != nil {
		return translate(err)
	}
	for _, t := range tokens {
		ok := true
		switch t.Kind {
		case lexer.Operator:
			ok = slices.Contains(operators, t.Value)
		case lexer.Bracket:
			ok = t.Value != "{" && t.Value != "}"
		case lexer.Bytes:
			ok = false
		}
		if ok {
			continue
		}
		msg := instead[t.Value]
		if msg == "" || t.Kind != lexer.Operator {
			msg = fmt.Sprintf("%q isn't available in these expressions", t.Value)
		}
		return &Error{Message: msg, Position: t.From + 1}
	}
	return nil
}

var unexpected = regexp.MustCompile(`(?s)^unexpected token (\w+)(?:\((".*")\))?$`)

// translate puts an error of expr-lang in this package's words.
func translate(err error) error {
	var f *file.Error
	if !errors.As(err, &f) {
		return &Error{Message: "this expression can't be used"}
	}
	out := &Error{Message: f.Message, Position: f.From + 1}
	m := unexpected.FindStringSubmatch(f.Message)
	switch {
	case strings.Contains(f.Message, "unexpected end"), m != nil && m[1] == string(lexer.EOF):
		out.Message = "the expression ends too early: something is missing, or a bracket isn't closed"
	case m != nil:
		out.Message = m[2] + " doesn't fit here"
	case strings.Contains(f.Message, "maximum allowed nodes"):
		out.Message = fmt.Sprintf("too long: at most %d names, values and operators", MaxNodes)
	case strings.HasPrefix(f.Message, "literal not terminated"):
		out.Message = "a quoted text isn't closed"
	case strings.HasPrefix(f.Message, "unknown name "):
		out.Message = unknown(strings.TrimPrefix(f.Message, "unknown name "))
	case strings.Contains(f.Message, " literal: "):
		out.Message = "this number can't be used"
	}
	return out
}

// kind is what a part of an expression gives.
type kind int

const (
	truth kind = iota
	number
	text
)

func (k kind) String() string { return [...]string{"true or false", "a number", "a text"}[k] }

// checker finds out what each part of an expression gives, and refuses what
// the language doesn't have. It notes the names it comes across.
type checker struct {
	uses    map[string]bool
	pattern int
}

func fail(n ast.Node, format string, args ...any) error {
	return &Error{Message: fmt.Sprintf(format, args...), Position: n.Location().From + 1}
}

func (c *checker) want(n ast.Node, op string, want kind) error {
	k, err := c.kind(n)
	if err == nil && k != want {
		err = fail(n, "%s needs %s here, and this gives %s", op, want, k)
	}
	return err
}

func (c *checker) kind(n ast.Node) (kind, error) {
	switch n := n.(type) {
	case *ast.BoolNode:
		return truth, nil
	case *ast.IntegerNode, *ast.FloatNode:
		return number, nil
	case *ast.StringNode:
		return text, nil
	case *ast.IdentifierNode:
		if k, ok := fields[n.Value]; ok {
			c.uses[n.Value] = true
			return k, nil
		}
		if f, ok := functions[n.Value]; ok {
			return 0, fail(n, "%s is written with brackets, as in %s", n.Value, f.example)
		}
		return 0, fail(n, "%s", unknown(n.Value))
	case *ast.UnaryNode:
		k := number
		if n.Operator == "!" || n.Operator == "not" {
			k = truth
		}
		return k, c.want(n.Node, n.Operator, k)
	case *ast.BinaryNode:
		return c.binary(n)
	case *ast.CallNode:
		return c.call(n)
	case *ast.ArrayNode:
		return 0, fail(n, "a list only goes after in, as in status in [\"completed\", \"cancelled\"]")
	}
	return 0, fail(n, "this isn't available in these expressions")
}

func (c *checker) both(n *ast.BinaryNode, k kind) error {
	if err := c.want(n.Left, n.Operator, k); err != nil {
		return err
	}
	return c.want(n.Right, n.Operator, k)
}

func (c *checker) binary(n *ast.BinaryNode) (kind, error) {
	switch n.Operator {
	case "&&", "||", "and", "or":
		return truth, c.both(n, truth)
	case "+", "-", "*":
		return number, c.both(n, number)
	case "contains", "startsWith", "endsWith":
		return truth, c.both(n, text)
	case "matches":
		if err := c.want(n.Left, n.Operator, text); err != nil {
			return 0, err
		}
		return truth, c.checkPattern(n.Right)
	case "in":
		return truth, c.in(n)
	case "==", "!=", "<", "<=", ">", ">=":
		l, err := c.kind(n.Left)
		if err != nil {
			return 0, err
		}
		r, err := c.kind(n.Right)
		if err != nil {
			return 0, err
		}
		if l != r {
			return 0, fail(n, "%s can't compare %s with %s", n.Operator, l, r)
		}
		if l == truth && n.Operator != "==" && n.Operator != "!=" {
			return 0, fail(n, "%s needs numbers or texts", n.Operator)
		}
		return truth, nil
	}
	return 0, fail(n, "%s isn't available in these expressions", n.Operator)
}

// in takes a list of fixed values of one kind: anything else would be false
// for every work, without a word.
func (c *checker) in(n *ast.BinaryNode) error {
	l, err := c.kind(n.Left)
	if err != nil {
		return err
	}
	list, ok := n.Right.(*ast.ArrayNode)
	if !ok || l == truth {
		return fail(n, "in looks for a text or a number in a list, as in status in [\"completed\", \"cancelled\"]")
	}
	for _, v := range list.Nodes {
		switch v.(type) {
		case *ast.StringNode, *ast.IntegerNode, *ast.FloatNode:
		default:
			return fail(v, "a list only holds fixed values")
		}
		if err := c.want(v, "in", l); err != nil {
			return err
		}
	}
	return nil
}

func (c *checker) checkPattern(n ast.Node) error {
	s, ok := n.(*ast.StringNode)
	if !ok {
		return fail(n, "matches needs a fixed pattern in quotes")
	}
	re, err := syntax.Parse(s.Value, syntax.Perl)
	if err != nil {
		var bad *syntax.Error
		if errors.As(err, &bad) {
			return fail(n, "this pattern can't be used: %s", bad.Code)
		}
		return fail(n, "this pattern can't be used")
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return fail(n, "this pattern can't be used")
	}
	if c.pattern += len(prog.Inst); c.pattern > maxPattern {
		return fail(n, "the patterns are too large; repeat less in them")
	}
	return nil
}

func (c *checker) call(n *ast.CallNode) (kind, error) {
	callee, ok := n.Callee.(*ast.IdentifierNode)
	if !ok {
		return 0, fail(n, "this isn't available in these expressions")
	}
	f, ok := functions[callee.Value]
	if !ok {
		if _, isField := fields[callee.Value]; isField {
			return 0, fail(n, "%s is written without brackets", callee.Value)
		}
		return 0, fail(n, "%s", unknown(callee.Value))
	}
	c.uses[callee.Value] = true
	if len(n.Arguments) != 1 {
		return 0, fail(n, "%s takes one value, as in %s", callee.Value, f.example)
	}
	if f.takes == text {
		return f.gives, c.want(n.Arguments[0], callee.Value, text)
	}
	if d, ok := n.Arguments[0].(*ast.IntegerNode); !ok || d.Value < 1 || d.Value > MaxDays {
		return 0, fail(n.Arguments[0], "%s takes a fixed number of days from 1 to %d, as in %s", callee.Value, MaxDays, f.example)
	}
	return f.gives, nil
}

// unknown says that there is no such name, and which one may be meant.
func unknown(name string) string {
	best, least := "", math.MaxInt
	for _, k := range names {
		d := distance(strings.ToLower(name), k)
		if d > 2 && len(name) >= 3 && strings.Contains(k, strings.ToLower(name)) {
			d = 2
		}
		if d < least {
			best, least = k, d
		}
	}
	if least <= 2 && least < len(name) {
		return fmt.Sprintf("unknown name %q; did you mean %s?", name, best)
	}
	return fmt.Sprintf("unknown name %q; the names are %s", name, strings.Join(names, ", "))
}

// distance is how many characters differ (Levenshtein). Names are ASCII.
func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := range len(a) {
		diag := row[0]
		row[0] = i + 1
		for j := range len(b) {
			cost := 1
			if a[i] == b[j] {
				cost = 0
			}
			diag, row[j+1] = row[j+1], min(row[j+1]+1, row[j]+1, diag+cost)
		}
	}
	return row[len(b)]
}
