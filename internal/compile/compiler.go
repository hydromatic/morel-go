// Licensed to Julian Hyde under one or more contributor license
// agreements.  See the NOTICE file distributed with this work
// for additional information regarding copyright ownership.
// Julian Hyde licenses this file to you under the Apache
// License, Version 2.0 (the "License"); you may not use this
// file except in compliance with the License.  You may obtain a
// copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND,
// either express or implied.  See the License for the specific
// language governing permissions and limitations under the
// License.

package compile

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/hydromatic/morel-go/internal/ast"
	"github.com/hydromatic/morel-go/internal/core"
	"github.com/hydromatic/morel-go/internal/eval"
	"github.com/hydromatic/morel-go/internal/token"
	"github.com/hydromatic/morel-go/internal/types"
)

// Bind is one name that a compiled statement binds, and the
// frame slot that holds its value after the statement runs.
type Bind struct {
	Pat  *core.IDPat
	Slot int
}

// Compiled is a statement ready to run: code that evaluates the
// statement's expressions and stores each bound name's value in
// its slot, the bindings to read back out (in pattern order),
// and the frame size.
type Compiled struct {
	Binds []Bind
	Code  eval.Code
	// Plan is the code of the bound expression — the code that
	// Sys.plan describes. For "val pat = exp" it is exp's code,
	// without the surrounding binding.
	Plan  eval.Code
	Slots int
}

// Statement compiles a declaration such as "val pat = exp".
// Values gives the runtime values of free names: built-ins and
// the results of earlier statements.
func Statement(decl core.Decl,
	values map[string]eval.Val, sys *types.System,
) (*Compiled, error) {
	c := &compiler{
		values:    values,
		slots:     map[*core.IDPat]int{},
		sys:       sys,
		planNames: new(int),
		patNames:  &patNamer{},
	}
	var code, plan eval.Code
	var ids []*core.IDPat
	// lint: sort until '^	}' where '^	case '
	switch d := decl.(type) {
	case *core.FloatingAttrDecl:
		// A floating attribute binds nothing and does nothing; it
		// compiles to unit so that a statement made of one has
		// something to evaluate.
		code = eval.Unit()
	case *core.NonRecValDecl:
		exp, err := c.compileExp(d.Exp)
		if err != nil {
			return nil, err
		}
		pat, err := c.compilePat(d.Pat)
		if err != nil {
			return nil, err
		}
		code = eval.Let(pat, exp, eval.Unit(), d.Span)
		plan = exp
		ids = core.PatIDs(d.Pat)
	case *core.RecValDecl:
		var err error
		code, err = c.compileRec(d, eval.Unit())
		if err != nil {
			return nil, err
		}
		for _, bind := range d.Binds {
			ids = append(ids, core.PatIDs(bind.Pat)...)
		}
		// Sys.plan describes the first bound function, as it does for
		// "val f = fn ..." (the recursive references resolve to the
		// slots compileRec already allocated).
		if len(d.Binds) > 0 {
			plan, err = c.compileExp(d.Binds[0].Exp)
			if err != nil {
				return nil, err
			}
		}
	default:
		return nil, &Error{
			Msg: "cannot compile " + decl.Op().String(),
		}
	}
	binds := make([]Bind, len(ids))
	for i, id := range ids {
		binds[i] = Bind{Pat: id, Slot: c.slots[id]}
	}
	return &Compiled{
		Binds: binds,
		Code:  code,
		Plan:  plan,
		Slots: c.nSlots,
	}, nil
}

// compiler converts Core to Code, assigning each bound variable
// a frame slot. Each function body gets its own compiler (and
// frame layout); a reference to an enclosing function's variable
// becomes a capture.
type compiler struct {
	values   map[string]eval.Val
	slots    map[*core.IDPat]int
	parent   *compiler
	sys      *types.System
	captures []eval.Capture
	nSlots   int
	// planNames counts the scan binders named after a node's
	// input, which the plan numbers in the order it prints them.
	// One count serves a statement and every function inside it.
	planNames *int
	// patNames numbers the variables a plan's patterns bind, as
	// they are met: three distinct "x"s print "x", "x_1", "x_2".
	// One numbering serves a statement and every function inside
	// it.
	patNames *patNamer
	// layout is where each variable would be on morel-java's
	// stack, which the plan's offsets count; see stackLayout.
	layout *stackLayout
	// recPeers are the bindings of the recursive declaration
	// whose expressions are being compiled; a function among them
	// has a slot for each.
	recPeers []*core.IDPat
	// letCase is the case that a let of a pattern became, "let
	// val v = e in case v of pat => body end", which morel-java
	// compiles as the let it was, pushing the pattern's variables
	// rather than starting a frame.
	letCase *core.Case
}

// resolveSlot returns the frame slot of a variable. A variable
// of an enclosing function is captured into a fresh slot of this
// frame — transitively, so each scope between the use and the
// declaration captures it in turn.
func (c *compiler) resolveSlot(pat *core.IDPat) (int, bool) {
	if slot, ok := c.slots[pat]; ok {
		return slot, true
	}
	if c.parent == nil {
		return 0, false
	}
	outer, ok := c.parent.resolveSlot(pat)
	if !ok {
		return 0, false
	}
	slot := c.nSlots
	c.nSlots++
	c.slots[pat] = slot
	c.captures = append(c.captures,
		eval.Capture{From: outer, To: slot})
	return slot, true
}

// literalCode is the code of a literal. A char is told apart from
// an int, which it shares a representation with, so that a plan
// writes the character rather than its code.
func literalCode(e *core.Literal) eval.Code {
	if e.Kind == ast.CharLiteralOp {
		if r, ok := e.Value.(rune); ok {
			return eval.ConstantChar(r)
		}
	}
	return eval.Constant(e.Value)
}

// compileCheck compiles a check of a checked type's conditions.
// The value and the condition are evaluated one after the other
// in this frame; the condition reads the value through a variable
// the enforcer bound, so evaluating it here costs nothing.
func (c *compiler) compileCheck(e *core.Check) (eval.Code, error) {
	value, err := c.compileExp(e.Value)
	if err != nil {
		return nil, err
	}
	cond, err := c.compileExp(e.Cond)
	if err != nil {
		return nil, err
	}
	return eval.CheckCode(value, cond, e.Value.Type(), e.TypeName,
		e.Blame, e.Kind != core.CheckAttempt,
		e.Kind == core.CheckRaise, e.Span), nil
}

func (c *compiler) compileExp(exp core.Exp) (eval.Code, error) {
	code, err := c.compileExp1(exp)
	if err != nil {
		return nil, err
	}
	// An expression that constructs a value from constants, such as
	// "[SOME 1, SOME 3]", is evaluated now, rather than each time the
	// code runs.
	code = foldCode(exp, code)
	// A built-in function passed as a value, as in "List.map
	// String.size", shows in the plan by its name, as it does in
	// morel-java: "constant(String.size)".
	if eval.IsBuiltinFn(code) {
		if name := builtinName(exp); name != "" {
			if v, ok := eval.ConstantValue(code); ok {
				return eval.NamedConstant(v,
					planFnName(name, exp.Type())), nil
			}
		}
	}
	return code, nil
}

func (c *compiler) compileExp1(exp core.Exp) (eval.Code, error) {
	// lint: sort until '^\t}' where '^\tcase '
	switch e := exp.(type) {
	case *core.Apply:
		return c.compileApply(e, false)
	case *core.Case:
		return c.compileCase(e, false)
	case *core.Check:
		return c.compileCheck(e)
	case *core.Con:
		if e.Datatype == variantTypeName {
			return c.compileVariantCon(e)
		}
		con := eval.Con{
			Datatype: e.Datatype,
			Name:     e.Name,
			Ordinal:  e.Ordinal,
		}
		if !e.HasArg {
			return eval.Constant(con), nil
		}
		return eval.Constant(eval.Fn(
			func(arg eval.Val) (eval.Val, error) {
				con2 := con
				con2.Arg = arg
				return con2, nil
			})), nil
	case *core.Fn:
		return c.compileFn(e)
	case *core.From:
		return c.compileFrom(e)
	case *core.ID:
		if slot, ok := c.resolveSlot(e.Pat); ok {
			return eval.GetSlot(slot, c.layout.offset(e.Pat),
				planName(e.Pat.Name)), nil
		}
		if sumType, ok := sumRef(e); ok {
			// A bare "sum", as in "group i compute sum", is a
			// reference to the aggregate, not a call of it, and
			// needs the same implementation an application gets.
			zero, err := sumEmptyZero(sumType, e.Span)
			if err != nil {
				return nil, err
			}
			return eval.Constant(eval.SumFn(zero)), nil
		}
		if v, ok := c.values[e.Pat.Name]; ok {
			return eval.Constant(v), nil
		}
		return nil, &Error{Msg: "not found: " + e.Pat.Name}
	case *core.Let:
		return c.compileLet(e, false)
	case *core.List:
		args := make([]eval.Code, len(e.Args))
		for i, arg := range e.Args {
			a, err := c.compileExp(arg)
			if err != nil {
				return nil, err
			}
			args[i] = a
		}
		return eval.Tuple(args), nil
	case *core.Literal:
		return literalCode(e), nil
	case *core.Local:
		// A "local" only scopes a datatype, which has no run-time
		// presence.
		return c.compileExp(e.Exp)
	case *core.Ordinal:
		// The counter is an ordinary hidden variable of the query
		// that maintains it, so a use inside a function captures it
		// like any other.
		slot, ok := c.resolveSlot(e.Pat)
		if !ok {
			return nil, &Error{Msg: "'ordinal' has no query"}
		}
		return eval.GetSlot(slot, 0, ordinalName), nil
	case *core.RangeList:
		return c.compileRangeList(e)
	case *core.Selector:
		return eval.Constant(eval.Nth(e.Index)), nil
	case *core.Tuple:
		args := make([]eval.Code, len(e.Args))
		for i, arg := range e.Args {
			a, err := c.compileExp(arg)
			if err != nil {
				return nil, err
			}
			args[i] = a
		}
		return eval.Tuple(args), nil
	case core.Rel:
		return c.compileRel(e)
	default:
		return nil, &Error{
			Msg: "cannot compile " + exp.Op().String(),
		}
	}
}

// compileRel compiles a relational node, by lowering it.
//
// The boundary morel-java's plan.md draws: "The compilers could
// lower at their own boundary, which would let the tree survive
// every *rewrite* pass and be lowered only for code generation."
// A tree is what the passes carry and what a plan prints; a step
// list is what runs, and this is where the one becomes the other.
//
// Nothing hands the compiler a tree yet -- the resolver returns a
// step list, and that is M7's third increment -- so this is the
// door, built before anything comes through it.
func (c *compiler) compileRel(rel core.Rel) (eval.Code, error) {
	lowered, reason := LowerRel(c.sys, rel)
	if lowered == nil {
		return nil, &Error{Msg: "cannot lower " + rel.OpName() +
			": " + reason}
	}
	if _, isRel := lowered.(core.Rel); isRel {
		// The lowering gave back a node, which would compile to
		// this again. A leaf is an expression and lowers to
		// itself, so this is a node it could not take apart.
		return nil, &Error{
			Msg: "cannot lower " + rel.OpName(),
		}
	}
	return c.compileExp(lowered)
}

// builtinFnInfo returns the qualified name and argument arity of
// the function in an application, when it is a built-in. The
// compiled plan names such a function; for anything else it
// returns "", 0. A built-in is referenced either directly, as a
// named value whose code is a bare function (an operator such as
// "op +"), or as a structure member, "Structure.member", which
// resolves to a field selection over a structure value.
func (c *compiler) builtinFnInfo(fnExp core.Exp,
	fnCode eval.Code,
) (string, int, int) {
	// lint: sort until '^\t}' where '^\tcase '
	switch fn := fnExp.(type) {
	case *core.Apply:
		sel, isSel := fn.Fn.(*core.Selector)
		id, isID := fn.Arg.(*core.ID)
		if !isSel || !isID {
			return "", 0, 0
		}
		name := id.Pat.Name + "." + sel.Name
		if _, ok := c.values[name]; !ok {
			return "", 0, 0
		}
		return planFnName(name, fn.Type()),
			builtinArity(fn.Type()), curriedArity(fn.Type())
	case *core.Con:
		// A datatype constructor applied to an argument renders as
		// "tyCon".
		return "tyCon", 1, 1
	case *core.ID:
		if !eval.IsBuiltinFn(fnCode) {
			return "", 0, 0
		}
		return planFnName(fn.Pat.Name, fn.Pat.T),
			builtinArity(fn.Pat.T), curriedArity(fn.Pat.T)
	case *core.Selector:
		// A field/tuple selector applied to a record renders as
		// "nth:N", where N is the field's canonical position.
		return "nth:" + strconv.Itoa(fn.Index), 1, 1
	default:
		return "", 0, 0
	}
}

// rangeFlattenName is "Range.flatten", the one enumerator whose
// argument is a list of ranges rather than a discrete set.
const rangeFlattenName = "Range.flatten"

// checkDiscreteSetOf refuses "Range.discreteSetOf" over an element
// type that is not discrete. A discrete set is one whose values can
// be enumerated and whose ranges merge when they are adjacent, and
// both need a successor function; "CLOSED ("a", "z")" has neither,
// so it is a continuous set or nothing.
//
// It is checked here, where the element type is known, rather than
// in the evaluator, which has no types.
func (c *compiler) checkDiscreteSetOf(e *core.Apply) error {
	if BuiltinName(e.Fn) != "Range.discreteSetOf" {
		return nil
	}
	fn, isFn := e.Fn.Type().(*types.Fn)
	if !isFn {
		return nil
	}
	named, isNamed := fn.Result.(*types.Named)
	if !isNamed || len(named.Args) != 1 {
		return nil
	}
	fault := eval.DiscreteFault(c.sys, named.Args[0])
	if fault == nil {
		return nil
	}
	return &Error{
		Span: e.Span,
		Msg:  "not a discrete type: " + fault.String(),
	}
}

// enumeratorElem returns the element type of a reference to a
// "Range" member that enumerates a domain -- "flatten", "toList",
// "toBag" -- and false for any other expression. The evaluator has
// no types, so the domain that an unbounded endpoint stands for,
// and the counting that decides whether a range is too long to
// expand, have to be settled here.
func (c *compiler) enumeratorElem(exp core.Exp) (types.Type, bool) {
	switch BuiltinName(exp) {
	case rangeFlattenName, "Range.toList", "Range.toBag":
	case DsComplementName:
		// The complement of a discrete set is a discrete set, so its
		// element is the set's argument rather than a collection's.
		fn, isFn := exp.Type().(*types.Fn)
		if !isFn {
			return nil, false
		}
		named, isNamed := fn.Result.(*types.Named)
		if !isNamed || len(named.Args) != 1 {
			return nil, false
		}
		return named.Args[0], true
	default:
		return nil, false
	}
	fn, ok := exp.Type().(*types.Fn)
	if !ok {
		return nil, false
	}
	elem := collectionElem(fn.Result)
	return elem, elem != nil
}

// sumRef returns the type of a reference to the "sum" aggregate,
// written bare or as a member of "Relational", and false for any
// other expression.
func sumRef(exp core.Exp) (*types.Fn, bool) {
	switch builtinRefName(exp) {
	case "Relational." + sumName, sumName, "Test.bagSum", "Test.listSum":
	default:
		return nil, false
	}
	fn, ok := exp.Type().(*types.Fn)
	return fn, ok
}

// sumEmptyZero is the additive zero a "sum" aggregate returns for
// an empty collection, so that its result carries the static
// element type (real 0.0, word 0w0) rather than the int 0 that a
// value-inspecting sum defaults to when no element reveals the
// type. There is no implementation of "sum" for an element type
// that is not a number, nor for one that nothing has settled, so
// a reference of such a type is an error.
func sumEmptyZero(fn *types.Fn, span token.Span) (eval.Val, error) {
	// lint: sort until '^\t}' where '^\tcase '
	switch fn.Result.String() {
	case decimalName:
		return eval.DecZero, nil
	case intName:
		return int32(0), nil
	case realName:
		return float32(0), nil
	case wordName:
		return uint64(0), nil
	}
	return nil, &Error{
		Span: span,
		Msg: "operator '" + sumName + "' not defined for type '" +
			fn.Param.String() + "'",
	}
}

// CheckDecimalLiterals reports the first "decimal" applied to a
// string literal that is not a decimal, as
// `decimal "12.x"` is.
//
// It runs before inlining, so that the literal it sees is one the
// program wrote. A literal that only appears after inlining, as in
// `let val s = "12.x" in decimal s end`, is not a compile error: the
// program wrote a variable, and applying "decimal" to a string that
// is not a literal raises Domain.
func CheckDecimalLiterals(decl core.Decl) error {
	var err error
	r := &rewriter{}
	r.exp = func(e core.Exp) (core.Exp, bool) {
		if apply, ok := e.(*core.Apply); ok && err == nil {
			if s, ok := decimalLiteralArg(apply); ok {
				if _, valid := eval.DecParseExact(s); !valid {
					err = &Error{
						Span: apply.Span,
						Msg:  "invalid decimal literal '" + s + "'",
					}
				}
			}
		}
		return nil, false
	}
	r.rewriteDecl(decl)
	return err
}

// decimalLiteralArg returns the string a call of the built-in
// "decimal" function is applied to, and false for anything else.
// A local declaration that shadows "decimal" gives the call another
// result type, which is how one is told from the other.
func decimalLiteralArg(e *core.Apply) (string, bool) {
	switch builtinRefName(e.Fn) {
	case decimalName, "Decimal." + decimalName:
	default:
		return "", false
	}
	if e.Type().String() != decimalName {
		return "", false
	}
	lit, ok := e.Arg.(*core.Literal)
	if !ok || lit.Kind != ast.StringLiteralOp {
		return "", false
	}
	s, ok := lit.Value.(string)
	return s, ok
}

// comparisonOperandType returns what one of the comparison
// operators "<", "<=", ">" and ">=" is being applied to, and false
// for any other expression. The operators apply to any type, and
// compare a value part by part at run time, so every part must have
// an order.
func comparisonOperandType(exp core.Exp) (types.Type, bool) {
	switch builtinRefName(exp) {
	case "op <", "op <=", "op >", "op >=":
	default:
		return nil, false
	}
	fn, ok := exp.Type().(*types.Fn)
	if !ok {
		return nil, false
	}
	// The parameter is a pair of values of the same type; either
	// half answers the question.
	pair, ok := fn.Param.(*types.Tuple)
	if !ok || len(pair.Args) != 2 {
		return nil, false
	}
	return pair.Args[0], true
}

// builtinRefName is the qualified name of a built-in referenced
// directly (an ID) or as a structure member (Structure.member),
// or "" for anything else.
func builtinRefName(fnExp core.Exp) string {
	switch fn := fnExp.(type) {
	case *core.Apply:
		sel, isSel := fn.Fn.(*core.Selector)
		id, isID := fn.Arg.(*core.ID)
		if isSel && isID {
			return id.Pat.Name + "." + sel.Name
		}
	case *core.ID:
		return fn.Pat.Name
	}
	return ""
}

// curriedArity is the number of curried arguments a built-in takes,
// used to collapse a fully applied curried built-in to apply2/apply3
// in the plan. It is the number of arrows in the type — except that
// a built-in whose parameter is a tuple takes it as a single
// argument (rendered via the tuple form) and its result, if a
// function, is applied separately, so its arity is 1. This keeps
// "(f o g) x" from folding the outer application into the compose.
func curriedArity(t types.Type) int {
	if fn, isFn := t.(*types.Fn); isFn {
		if _, isTuple := fn.Param.(*types.Tuple); isTuple {
			return 1
		}
	}
	n := 0
	for {
		fn, isFn := t.(*types.Fn)
		if !isFn {
			return n
		}
		n++
		t = fn.Result
	}
}

// planFnName is a built-in's name as the compiled plan shows it:
// structure-qualified and type-directed. An arithmetic operator
// resolves to its type-specific member (Int.+, Real.+, Word.+,
// Int.mod, Real./); "@" and "^" resolve to List.@ and String.^; a
// top-level alias resolves to the member it names (map ->
// List.map, ignore -> General.ignore). Polymorphic operators (=,
// <, div, elem) and already-qualified names are shown as-is.
func planFnName(name string, t types.Type) string {
	if name == "Relational."+sumName {
		// morel-java's plan names the instance it chose, so that a
		// plan says which of "sum"'s types was meant. It specializes
		// only where the element type is settled, and never for word.
		if suffix := sumInstance(t); suffix != "" {
			return name + "$" + suffix
		}
		return name
	}
	if name == "Relational.sumOpt" {
		// As for "sum", the instance, named by the element type.
		if fn, isFn := t.(*types.Fn); isFn {
			if elem := types.ElemOf(fn.Param); elem != nil {
				switch s := elem.String(); s {
				case decimalName, intName, realName:
					return name + "$" + s
				}
			}
		}
		return name
	}
	if strings.Contains(name, ".") {
		return name
	}
	if op, isOp := strings.CutPrefix(name, "op "); isOp {
		// lint: sort until '^\t\t}' where '^\t\tcase '
		switch op {
		case "*", "+", "-", "/":
			return arithStruct(t) + "." + op
		case "@":
			return "List.@"
		case "^":
			return "String.^"
		case "div", "mod":
			return arithStruct(t) + "." + op
		case "o":
			return "General.o"
		default:
			return op
		}
	}
	if name == "abs" {
		// "abs" is overloaded on int and real, as the arithmetic
		// operators are, so its structure comes from the operand
		// type rather than from the alias table.
		return arithStruct(t) + ".abs"
	}
	if q, ok := planAliases[name]; ok {
		return q
	}
	return name
}

// arithStruct is the structure ("Int", "Real", or "Word") of an
// arithmetic operator or function, taken from its operand type.
// A binary operator's parameter is a tuple, a unary function's is
// the operand itself.
func arithStruct(t types.Type) string {
	fn, ok := t.(*types.Fn)
	if !ok {
		return "Int"
	}
	arg := fn.Param
	if tup, ok := arg.(*types.Tuple); ok && len(tup.Args) > 0 {
		arg = tup.Args[0]
	}
	// lint: sort until '^\t}' where '^\tcase '
	switch arg.String() {
	case "decimal":
		return "Decimal"
	case "real":
		return "Real"
	case "word":
		return "Word"
	default:
		return "Int"
	}
}

// sumInstance is the element type that "sum" was specialized to, as
// morel-java's plan spells it, or "" if nothing settled it -- a
// "compute sum over" whose type is still a variable, say. Word is
// absent because morel-java does not specialize it.
func sumInstance(t types.Type) string {
	fn, ok := t.(*types.Fn)
	if !ok {
		return ""
	}
	// lint: sort until '^\t}' where '^\tcase '
	switch s := fn.Result.String(); s {
	case "decimal", intName, realName:
		// "decimal" is named as a literal because the type exists
		// only once the Decimal structure does.
		return s
	default:
		return ""
	}
}

// planAliases maps a top-level alias to the structure member it
// names, as the compiled plan shows it.
var planAliases = map[string]string{
	// lint: sort until '^}' where '^\t"'
	"app":       "List.app",
	bagTyCon:    bagFromListName,
	"chr":       "Char.chr",
	"clearEnv":  "Sys.clearEnv",
	"env":       "Sys.env",
	"explode":   "String.explode",
	"foldl":     "List.foldl",
	"foldr":     "List.foldr",
	"getItem":   "List.getItem",
	"getOpt":    "Option.getOpt",
	"hd":        "List.hd",
	"ignore":    "General.ignore",
	"implode":   "String.implode",
	"isSome":    "Option.isSome",
	lengthName:  "List.length",
	"map":       "List.map",
	"maxBy":     "Relational.maxBy",
	"minBy":     "Relational.minBy",
	"null":      "List.null",
	"ord":       "Char.ord",
	"plan":      "Sys.plan",
	"planEx":    "Sys.planEx",
	"planOf":    "Sys.planOf",
	"rev":       "List.rev",
	"set":       "Sys.set",
	"show":      "Sys.show",
	"showAll":   "Sys.showAll",
	"size":      "String.size",
	"str":       "String.str",
	"substring": "String.substring",
	"tabulate":  "List.tabulate",
	"tl":        "List.tl",
	"unset":     "Sys.unset",
	"valOf":     "Option.valOf",
}

// builtinArity is the number of arguments a function type takes at
// once: the size of its parameter tuple, or 1 when the parameter
// is not a tuple.
func builtinArity(t types.Type) int {
	fn, isFn := t.(*types.Fn)
	if !isFn {
		return 1
	}
	if tup, isTuple := fn.Param.(*types.Tuple); isTuple {
		return len(tup.Args)
	}
	return 1
}

// compileFrom compiles a query into a pipeline of stages that
// scan collections and filter rows, then collect each surviving
// row. A scan's source is compiled in the current scope, so a
// later scan may depend on an earlier one's variables; its pattern
// gets frame slots, which the following stages and the collected
// value read. With a trailing yield, the collected value is the
// yield expression; otherwise it is the row itself — the sole
// bound variable, or a record of all the scan variables in label
// order.
func (c *compiler) compileFrom(from *core.From) (eval.Code, error) {
	// A query that something counts holds its counter in a hidden
	// variable, allocated before the steps that read it compile.
	ordinalSlot := -1
	if from.Ordinal != nil {
		ordinalSlot = c.allocSlot(from.Ordinal)
	}
	b := &fromBuilder{c: c, base: c.layout, ordinal: from.Ordinal}
	defer func() { c.layout = b.base }()
	for i := 0; i < len(from.Steps); i++ {
		consumed, err := b.addHashScan(from.Steps, i)
		if err != nil {
			return nil, err
		}
		if consumed > 0 {
			i += consumed - 1
			continue
		}
		err = b.add(from.Steps[i])
		if err != nil {
			return nil, err
		}
	}
	collect := c.rowCode(b.rowPats, collectionElem(from.T))
	if b.yieldExp != nil {
		var err error
		collect, err = c.compileExp(b.yieldExp)
		if err != nil {
			return nil, err
		}
	}
	query := eval.From(b.allSlots, b.stages, collect, ordinalSlot)
	c.layout = b.base
	if b.intoFn != nil {
		fn, err := c.compileExp(b.intoFn)
		if err != nil {
			return nil, err
		}
		return eval.Into(query, fn), nil
	}
	if from.Kind == ast.ExistsOp {
		return eval.Exists(query), nil
	}
	if from.Kind == ast.ForallOp {
		return eval.Forall(query), nil
	}
	return query, nil
}

// fromBuilder accumulates a query's pipeline: its stages, the
// patterns making up the current row (rowPats, replaced by a group
// or through), every bound slot (allSlots), and a trailing yield or
// into.
type fromBuilder struct {
	c        *compiler
	stages   []eval.FromStage
	rowPats  []core.Pat
	allSlots []int
	yieldExp core.Exp
	intoFn   core.Exp
	// base is the stack layout below the query, which a step
	// that replaces the row returns to.
	base *stackLayout
	// ordinal is the query's "ordinal" variable, or nil.
	ordinal *core.IDPat
}

// add compiles one query step into the builder.
func (b *fromBuilder) add(step core.FromStep) error {
	// lint: sort until '^\t}' where '^\tcase '
	switch s := step.(type) {
	case *core.GroupStep:
		stage, outPats, err := b.c.compileGroup(s)
		if err != nil {
			return err
		}
		b.rebind(stage, outPats)
		return nil
	case *core.Into:
		b.intoFn = s.Fn
		return nil
	case *core.Through:
		stage, err := b.c.compileThrough(s, b.rowPats)
		if err != nil {
			return err
		}
		b.rebind(stage, []core.Pat{s.Pat})
		return nil
	case *core.Yield:
		if s.Fields != nil {
			stage, outPats, err := b.c.compileYield(s)
			if err != nil {
				return err
			}
			b.rebind(stage, outPats)
			return nil
		}
		b.yieldExp = s.Exp
		return nil
	default:
		independent := false
		if scan, isScan := step.(*core.Scan); isScan {
			independent = b.independent(scan.Exp)
		}
		stage, err := b.c.compileStep(step, &b.rowPats)
		if err != nil {
			return err
		}
		if ss, isScan := stage.(*eval.ScanStage); isScan {
			ss.Independent = independent
		}
		b.stages = append(b.stages, stage)
		if scan, ok := step.(*core.Scan); ok {
			b.allSlots = append(b.allSlots,
				b.c.patSlots([]core.Pat{scan.Pat})...)
		}
		return nil
	}
}

// rebind adds a stage that replaces the current row with new fields.
func (b *fromBuilder) rebind(stage eval.FromStage, outPats []core.Pat) {
	ids := make([]*core.IDPat, 0, len(outPats))
	for _, p := range outPats {
		ids = append(ids, core.PatIDs(p)...)
	}
	b.c.layout = b.base.push(ids)
	b.stages = append(b.stages, stage)
	b.rowPats = outPats
	b.allSlots = append(b.allSlots, b.c.patSlots(outPats)...)
}

// compileThrough compiles a through step: the input row's value
// feeds the function, and the pattern binds each element of the
// result to fresh slots.
func (c *compiler) compileThrough(t *core.Through, rowPats []core.Pat,
) (eval.FromStage, error) {
	row := c.rowCode(rowPats, nil)
	fn, err := c.compileExp(t.Fn)
	if err != nil {
		return nil, err
	}
	pat, err := c.compilePat(t.Pat)
	if err != nil {
		return nil, err
	}
	return &eval.ThroughStage{Row: row, Fn: fn, Pat: pat}, nil
}

// patSlots returns the frame slots of the patterns' variables.
func (c *compiler) patSlots(pats []core.Pat) []int {
	ids := sortedVarIDs(pats)
	slots := make([]int, len(ids))
	for i, id := range ids {
		slots[i] = c.slots[id]
	}
	return slots
}

// compileGroup compiles a group step, returning its stage and the
// output field patterns (the query's variables downstream). The key
// and aggregate-argument expressions are compiled over the input
// row's slots; each key and aggregate gets an output slot.
func (c *compiler) compileGroup(g *core.GroupStep) (eval.FromStage,
	[]core.Pat, error,
) {
	keys := make([]eval.GroupKeyCode, len(g.Keys))
	outPats := make([]core.Pat, 0, len(g.Keys)+len(g.Aggs))
	for i, k := range g.Keys {
		code, err := c.compileExp(k.Exp)
		if err != nil {
			return nil, nil, err
		}
		keys[i] = eval.GroupKeyCode{Code: code, Slot: c.allocSlot(k.Pat)}
		outPats = append(outPats, k.Pat)
	}
	aggs := make([]eval.GroupAggCode, len(g.Aggs))
	for i, a := range g.Aggs {
		fn, err := c.compileExp(a.Fn)
		if err != nil {
			return nil, nil, err
		}
		if sumType, ok := sumRef(a.Fn); ok {
			var zero eval.Val
			zero, err = sumEmptyZero(sumType, a.Span)
			if err != nil {
				return nil, nil, err
			}
			fn = eval.Constant(eval.SumFn(zero))
		}
		var arg eval.Code
		if a.Arg != nil {
			arg, err = c.compileExp(a.Arg)
			if err != nil {
				return nil, nil, err
			}
		}
		aggs[i] = eval.GroupAggCode{
			Fn: fn, Arg: arg, Slot: c.allocSlot(a.Pat),
			Span: a.Span,
		}
		outPats = append(outPats, a.Pat)
	}
	return &eval.GroupStage{Keys: keys, Aggs: aggs}, outPats, nil
}

// compileYield compiles a mid-query "yield" into a stage that
// rebinds the row: each field's value is computed from the input
// row and written to a fresh output slot that later steps read.
func (c *compiler) compileYield(y *core.Yield) (eval.FromStage,
	[]core.Pat, error,
) {
	fields := make([]eval.YieldFieldCode, len(y.Fields))
	outPats := make([]core.Pat, len(y.Fields))
	for i, f := range y.Fields {
		code, err := c.compileExp(f.Exp)
		if err != nil {
			return nil, nil, err
		}
		fields[i] = eval.YieldFieldCode{Code: code, Slot: c.allocSlot(f.Pat)}
		outPats[i] = f.Pat
	}
	return &eval.YieldStage{Fields: fields}, outPats, nil
}

// compileStep compiles one query step (other than a trailing
// yield) to a pipeline stage, recording each scan's pattern in
// scanPats.
func (c *compiler) compileStep(step core.FromStep,
	scanPats *[]core.Pat,
) (eval.FromStage, error) {
	// lint: sort until '^\t}' where '^\tcase '
	switch s := step.(type) {
	case *core.Distinct:
		ids := sortedVarIDs(*scanPats)
		slots := make([]int, len(ids))
		for i, id := range ids {
			slots[i] = c.allocSlot(id)
		}
		return &eval.DistinctStage{Slots: slots}, nil
	case *core.Order:
		err := c.checkComparable(s.Exp.Type(), s.Span)
		if err != nil {
			return nil, err
		}
		key, err := c.compileExp(s.Exp)
		if err != nil {
			return nil, err
		}
		return &eval.OrderStage{Key: key}, nil
	case *core.Scan:
		name := c.scanName(s.Pat)
		source, err := c.compileExp(s.Exp)
		if err != nil {
			return nil, err
		}
		c.layout = c.layout.push(core.PatIDs(s.Pat))
		pat, err := c.compilePat(s.Pat)
		if err != nil {
			return nil, err
		}
		if s.Join == ast.LeftJoinOp || s.Join == ast.RightJoinOp ||
			s.Join == ast.FullJoinOp {
			var cond eval.Code
			if s.On != nil {
				cond, err = c.compileExp(s.On)
				if err != nil {
					return nil, err
				}
			}
			leftSlots := c.patSlots(*scanPats)
			*scanPats = append(*scanPats, s.Pat)
			return &eval.JoinStage{
				Name:      name,
				Source:    source,
				Pat:       pat,
				Cond:      cond,
				LeftSlots: leftSlots,
				PatSlots:  c.patSlots([]core.Pat{s.Pat}),
				Left:      s.Join == ast.LeftJoinOp,
				Full:      s.Join == ast.FullJoinOp,
			}, nil
		}
		*scanPats = append(*scanPats, s.Pat)
		return &eval.ScanStage{Source: source, Pat: pat, Name: name}, nil
	case *core.SetOp:
		return c.compileSetOp(s, *scanPats)
	case *core.SkipStep:
		count, err := c.compileExp(s.Exp)
		if err != nil {
			return nil, err
		}
		return &eval.SkipStage{Count: count}, nil
	case *core.TakeStep:
		count, err := c.compileExp(s.Exp)
		if err != nil {
			return nil, err
		}
		return &eval.TakeStage{Count: count}, nil
	case *core.Where:
		cond, err := c.compileExp(s.Exp)
		if err != nil {
			return nil, err
		}
		return &eval.WhereStage{Cond: cond}, nil
	default:
		return nil, &Error{Msg: "cannot compile " + s.Op().String()}
	}
}

// compileSetOp compiles a union/intersect/except step. Its
// arguments are collections of the row type, compiled in the
// enclosing scope. A row is a record when several scan variables
// are in scope so far, or a single value otherwise.
func (c *compiler) compileSetOp(s *core.SetOp, scanPats []core.Pat,
) (eval.FromStage, error) {
	args := make([]eval.Code, len(s.Args))
	for i, arg := range s.Args {
		a, err := c.compileExp(arg)
		if err != nil {
			return nil, err
		}
		args[i] = a
	}
	ids := sortedVarIDs(scanPats)
	slots := make([]int, len(ids))
	for i, id := range ids {
		slots[i] = c.allocSlot(id)
	}
	// A one-variable row is a bare value unless it is a one-field
	// record, whose sole field has the variable's name; the
	// arguments' element type tells the two apart.
	atom := true
	if len(ids) == 1 && len(s.Args) > 0 {
		elem := collectionElem(s.Args[0].Type())
		atom = !singletonRecord(elem, ids[0].Name)
	}
	return &eval.SetOpStage{
		Args:     args,
		Kind:     setOpKinds[s.Kind],
		Distinct: s.Distinct,
		Slots:    slots,
		Atom:     atom,
	}, nil
}

// checkComparable rejects a type that has no order. Values are
// compared part by part, so every part must have one, and a
// function has none. Span is where the value to be compared was
// written.
func (c *compiler) checkComparable(t types.Type,
	span token.Span,
) error {
	return c.checkComparable1(t, span, map[string]bool{})
}

// checkComparable1 is checkComparable, carrying the datatypes it
// has already descended into; a datatype may be recursive.
func (c *compiler) checkComparable1(t types.Type, span token.Span,
	seen map[string]bool,
) error {
	// lint: sort until '^\t}' where '^\tcase '
	switch t := t.(type) {
	case *types.Collection:
		return c.checkComparable1(t.Elem, span, seen)
	case *types.Fn:
		return &Error{
			Span: span,
			Msg: "comparison not defined for type '" + t.String() +
				"'",
		}
	case *types.List:
		return c.checkComparable1(t.Elem, span, seen)
	case *types.Named:
		for _, arg := range t.Args {
			err := c.checkComparable1(arg, span, seen)
			if err != nil {
				return err
			}
		}
		if seen[t.Name] {
			return nil
		}
		seen[t.Name] = true
		for _, con := range c.sys.Constructors(t.Name) {
			if con.Arg == nil {
				continue
			}
			err := c.checkComparable1(con.Arg, span, seen)
			if err != nil {
				return err
			}
		}
	case *types.Record:
		for _, f := range t.Fields {
			err := c.checkComparable1(f.Type, span, seen)
			if err != nil {
				return err
			}
		}
	case *types.Tuple:
		for _, arg := range t.Args {
			err := c.checkComparable1(arg, span, seen)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// setOpKinds maps a set-operation Op to its evaluator kind.
var setOpKinds = map[ast.Op]eval.SetOpKind{
	ast.UnionOp:     eval.SetUnion,
	ast.IntersectOp: eval.SetIntersect,
	ast.ExceptOp:    eval.SetExcept,
}

// rowCode is the code for a query row that has no explicit yield:
// the sole bound variable's value, or a record (a []Val in
// label-sorted order) of all the row variables. A single variable
// is a bare value — unless it is the sole field of a one-field
// record row (from "yield {x = e}"), in which case its value is
// wrapped. That case is told apart from a lone variable that
// happens to hold a record (a scan of records) by elem being a
// one-field record whose label is the variable's name.
func (c *compiler) rowCode(pats []core.Pat, elem types.Type) eval.Code {
	ids := sortedVarIDs(pats)
	if len(ids) == 1 && !singletonRecord(elem, ids[0].Name) {
		return eval.GetSlot(c.slots[ids[0]], c.layout.offset(ids[0]),
			planName(ids[0].Name))
	}
	args := make([]eval.Code, len(ids))
	for i, id := range ids {
		args[i] = eval.GetSlot(c.slots[id], c.layout.offset(id),
			planName(id.Name))
	}
	return eval.Tuple(args)
}

// singletonRecord reports whether elem is a record with a single
// field of the given label.
func singletonRecord(elem types.Type, label string) bool {
	rec, ok := elem.(*types.Record)
	return ok && len(rec.Fields) == 1 && rec.Fields[0].Label == label
}

// collectionElem is the element type of a list or bag type.
func collectionElem(t types.Type) types.Type {
	switch t := t.(type) {
	case *types.List:
		return t.Elem
	case *types.Named:
		if len(t.Args) == 1 {
			return t.Args[0]
		}
	}
	return nil
}

// sortedVarIDs is the patterns' bound variables, sorted by name —
// the order of a row record's fields, and of the query's saved
// frame slots.
func sortedVarIDs(pats []core.Pat) []*core.IDPat {
	ids := make([]*core.IDPat, 0, len(pats))
	for _, pat := range pats {
		ids = append(ids, core.PatIDs(pat)...)
	}
	sort.Slice(ids, func(i, j int) bool {
		return ids[i].Name < ids[j].Name
	})
	return ids
}

// compileFn compiles a function body in its own scope, then
// emits code that creates the closure, capturing whatever the
// body referenced from enclosing scopes.
func (c *compiler) compileFn(fn *core.Fn) (eval.Code, error) {
	inner := &compiler{
		values:    c.values,
		slots:     map[*core.IDPat]int{},
		parent:    c,
		sys:       c.sys,
		planNames: c.planNames,
		patNames:  c.patNames,
		layout: c.layout.frame(&rewriter{sys: c.sys},
			[]core.Exp{fn.Exp}, [][]*core.IDPat{{fn.IDPat}},
			c.recPeers)[0],
	}
	param, err := inner.compilePat(fn.IDPat)
	if err != nil {
		return nil, err
	}
	// Named before the body, whose patterns come after it in the
	// plan.
	paramName := c.patDesc(fn.IDPat)
	body, err := inner.compileTail(fn.Exp)
	if err != nil {
		return nil, err
	}
	return eval.MakeClosure(param, paramName, body,
		inner.captures, inner.nSlots), nil
}

// compileBody compiles a let body, in tail position if the let is.
func (c *compiler) compileBody(exp core.Exp, tail bool) (eval.Code,
	error,
) {
	if tail {
		return c.compileTail(exp)
	}
	return c.compileExp(exp)
}

// compileApply compiles a function application; tail is true when
// it is in tail position (rendered as tailApply). The function and
// argument are never in tail position.
func (c *compiler) compileApply(e *core.Apply, tail bool) (eval.Code,
	error,
) {
	code, ok, err := c.compileRangeMember(e)
	if ok || err != nil {
		return code, err
	}
	err = c.checkDiscreteSetOf(e)
	if err != nil {
		return nil, err
	}
	fn, err := c.compileExp(e.Fn)
	if err != nil {
		return nil, err
	}
	if elem, ok := c.enumeratorElem(e.Fn); ok {
		// Enumeration over a known element type: an endpoint left
		// unbounded is the end of that type's domain.
		d := eval.DiscreteFor(c.sys, elem)
		switch BuiltinName(e.Fn) {
		case rangeFlattenName:
			fn = eval.Constant(eval.RangeFlatten(d))
		case DsComplementName:
			fn = eval.Constant(eval.RangeDiscreteComplement(d))
		default:
			fn = eval.Constant(eval.RangeToList(d))
		}
	}
	if sumType, ok := sumRef(e.Fn); ok {
		var zero eval.Val
		zero, err = sumEmptyZero(sumType, e.Span)
		if err != nil {
			return nil, err
		}
		fn = eval.Constant(eval.SumFn(zero))
	}
	if t, ok := comparisonOperandType(e.Fn); ok {
		err = c.checkComparable(t, e.Span)
		if err != nil {
			return nil, err
		}
	}
	if s, ok := decimalLiteralArg(e); ok {
		if d, valid := eval.DecParseExact(s); valid {
			// A literal becomes the value, so the plan holds the
			// value rather than a call of "decimal". An invalid one
			// is left alone: it is a compile error only where the
			// program wrote it, which CheckDecimalLiterals has
			// already decided, and reaching it now means inlining
			// put it here, where it raises Domain at run time.
			return eval.Constant(d), nil
		}
	}
	name, arity, curried := c.builtinFnInfo(e.Fn, fn)
	setCode, isSet, err := c.compileElemSet(e, name)
	if isSet || err != nil {
		return setCode, err
	}
	compileArg := c.compileExp
	if _, isTuple := e.Arg.(*core.Tuple); isTuple && arity > 1 {
		// A tuple of arguments is compiled argument by argument, each
		// folded on its own, so that the call is "apply2 (f, a, b)".
		compileArg = c.compileExp1
	}
	arg, err := compileArg(e.Arg)
	if err != nil {
		return nil, err
	}
	if code, folded := foldSelector(e.Fn, arg); folded {
		return code, nil
	}
	return eval.Apply(fn, arg, e.Span, name, arity, curried, tail), nil
}

// foldSelector folds a field selection whose record is already
// known — a member of a built-in structure, such as "List.nil" —
// to the field's value, so that the plan reads "constant([])"
// rather than a selector applied to the whole structure.
//
// It fires only when the record is a value that has the field to
// hand. A directory (the "file" value) is a record whose fields
// are its entries, but it reads them as it is browsed, so it is
// left to be selected from at run time.
func foldSelector(fnExp core.Exp, arg eval.Code) (eval.Code, bool) {
	sel, isSelector := fnExp.(*core.Selector)
	if !isSelector {
		return nil, false
	}
	v, isConstant := eval.ConstantValue(arg)
	if !isConstant {
		return nil, false
	}
	fields, isRecord := v.([]eval.Val)
	if !isRecord || sel.Index < 0 || sel.Index >= len(fields) {
		return nil, false
	}
	return eval.Constant(fields[sel.Index]), true
}

// compileTail compiles an expression in tail position. Tail-ness
// flows to a let's body (not its init) and to an application (shown
// as tailApply); anything else compiles normally.
func (c *compiler) compileTail(exp core.Exp) (eval.Code, error) {
	if isConstant(exp) {
		// A constant, such as "[1, 2]", contains no tail call; fold it.
		return c.compileExp(exp)
	}
	// lint: sort until '^\t}' where '^\tcase '
	switch e := exp.(type) {
	case *core.Apply:
		return c.compileApply(e, true)
	case *core.Case:
		return c.compileCase(e, true)
	case *core.Let:
		return c.compileLet(e, true)
	case *core.Local:
		return c.compileTail(e.Exp)
	default:
		return c.compileExp(exp)
	}
}

func (c *compiler) compileCase(caseExp *core.Case, tail bool) (
	eval.Code, error,
) {
	scrutinee, err := c.compileExp(caseExp.Exp)
	if err != nil {
		return nil, err
	}
	frames := c.caseFrames(caseExp)
	layout, recPeers := c.layout, c.recPeers
	defer func() { c.layout, c.recPeers = layout, recPeers }()
	clauses := make([]eval.MatchClause, len(caseExp.Matches))
	for i, m := range caseExp.Matches {
		pat, err := c.compilePat(m.Pat)
		if err != nil {
			return nil, err
		}
		// Named before the body, whose patterns come after it in
		// the plan.
		patDesc := c.patDesc(m.Pat)
		c.layout = frames[i]
		if caseExp != c.letCase {
			c.recPeers = nil
		}
		body, err := c.compileBody(m.Exp, tail)
		if err != nil {
			return nil, err
		}
		clauses[i] = eval.MatchClause{
			Pat: pat, Body: body, PatDesc: patDesc,
		}
	}
	return eval.Case(scrutinee, clauses, caseExp.Span, tail), nil
}

// caseFrames is the layout each arm of a case starts with. An arm
// is a frame of its own, as a function is, except in the case a
// let of a pattern became, whose one arm pushes its variables.
func (c *compiler) caseFrames(caseExp *core.Case) []*stackLayout {
	pats := make([][]*core.IDPat, len(caseExp.Matches))
	exps := make([]core.Exp, len(caseExp.Matches))
	for i, m := range caseExp.Matches {
		pats[i] = core.PatIDs(m.Pat)
		exps[i] = m.Exp
	}
	if caseExp == c.letCase {
		return []*stackLayout{c.layout.push(pats[0])}
	}
	return c.layout.frame(&rewriter{sys: c.sys}, exps, pats, c.recPeers)
}

// scanName is how the plan writes a scan's pattern. A binder
// named after a node's input, "$0" or "$1", is "v$" and its
// position among such binders in the plan, so that the text does
// not depend on how the binder came to be; reads of it remain
// "$0" and "$1".
func (c *compiler) scanName(p core.Pat) string {
	if id, isID := p.(*core.IDPat); isID &&
		(id.Name == "$0" || id.Name == "$1") {
		if c.planNames == nil {
			c.planNames = new(int)
		}
		n := *c.planNames
		*c.planNames++
		return "v$" + strconv.Itoa(n)
	}
	return c.patDesc(p)
}

// planName is the name a variable prints under in a plan: the id's
// name for the scan a lowering named after a node's id, "r1" for
// "$r1$", and otherwise the variable's own.
func planName(name string) string {
	if len(name) > 2 && strings.HasPrefix(name, "$") &&
		strings.HasSuffix(name, "$") {
		return name[1 : len(name)-1]
	}
	return name
}

// patDesc renders a core pattern as the compiled plan shows it,
// keeping the variable names the compiled pattern discards, each
// numbered across the plan; see patNamer.
func (c *compiler) patDesc(p core.Pat) string {
	// lint: sort until '^\t}' where '^\tcase '
	switch p := p.(type) {
	case *core.AsPat:
		return c.patNames.name(p.Pat) + " as " + c.patDesc(p.Body)
	case *core.Con0Pat:
		return p.Name
	case *core.ConPat:
		return p.Name + " " + c.patDesc(p.Arg)
	case *core.ConsPat:
		return c.patDesc(p.Head) + " :: " + c.patDesc(p.Tail)
	case *core.IDPat:
		return c.patNames.name(p)
	case *core.ListPat:
		return "[" + c.joinPatDesc(p.Args) + "]"
	case *core.LiteralPat:
		return fmt.Sprintf("%v", p.Value)
	case *core.TuplePat:
		return "(" + c.joinPatDesc(p.Args) + ")"
	case *core.WildcardPat:
		return "_"
	default:
		return "_"
	}
}

// joinPatDesc renders patterns, comma-separated.
func (c *compiler) joinPatDesc(pats []core.Pat) string {
	parts := make([]string, len(pats))
	for i, p := range pats {
		parts[i] = c.patDesc(p)
	}
	return strings.Join(parts, ", ")
}

// patNamer numbers the variables of a plan's patterns. The first
// variable of a name prints as the name, and each distinct variable
// of the same name met after it gets the next suffix, so "x_1",
// "x_2"; a variable met again prints as it did before. A plan is
// read as text, so distinct variables must not print alike there,
// as they would if each were numbered only within its own scope.
type patNamer struct {
	suffix map[*core.IDPat]int
	next   map[string]int
}

// name is the name a variable prints under in the plan.
func (n *patNamer) name(p *core.IDPat) string {
	base := planName(p.Name)
	if n == nil {
		return base
	}
	i, ok := n.suffix[p]
	if !ok {
		if n.suffix == nil {
			n.suffix = map[*core.IDPat]int{}
			n.next = map[string]int{}
		}
		i = n.next[base]
		n.next[base] = i + 1
		n.suffix[p] = i
	}
	if i == 0 {
		return base
	}
	return base + "_" + strconv.Itoa(i)
}

// compilePat compiles a pattern, allocating a slot for each name
// it binds.
func (c *compiler) compilePat(pat core.Pat) (eval.Pat, error) {
	for _, id := range core.PatIDs(pat) {
		c.allocSlot(id)
	}
	return c.patCode(pat)
}

// variantConPat is the pattern of a constructor of the variant
// datatype, with arg, the pattern of its argument, nil if it has
// none.
func (c *compiler) variantConPat(name string, arg eval.Pat) eval.Pat {
	sys := c.sys
	return eval.VariantConPat{
		Name: name,
		Arg:  arg,
		Constructor: func(v eval.Variant) (string, eval.Val) {
			return variantConstructor(sys, v)
		},
	}
}

func (c *compiler) patCode(pat core.Pat) (eval.Pat, error) {
	// lint: sort until '^\t}' where '^\tcase '
	switch p := pat.(type) {
	case *core.AsPat:
		body, err := c.patCode(p.Body)
		if err != nil {
			return nil, err
		}
		return eval.AsPat{Slot: c.slots[p.Pat], Body: body}, nil
	case *core.Con0Pat:
		if p.Datatype == variantTypeName {
			return c.variantConPat(p.Name, nil), nil
		}
		con0Pat := eval.Con0Pat{
			Datatype: p.Datatype,
			Ordinal:  p.Ordinal,
		}
		return con0Pat, nil
	case *core.ConPat:
		arg, err := c.patCode(p.Arg)
		if err != nil {
			return nil, err
		}
		if p.Datatype == variantTypeName {
			return c.variantConPat(p.Name, arg), nil
		}
		conPat := eval.ConAppPat{
			Arg:      arg,
			Datatype: p.Datatype,
			Ordinal:  p.Ordinal,
		}
		return conPat, nil
	case *core.ConsPat:
		head, err := c.patCode(p.Head)
		if err != nil {
			return nil, err
		}
		tail, err := c.patCode(p.Tail)
		if err != nil {
			return nil, err
		}
		return eval.ConsPat{Head: head, Tail: tail}, nil
	case *core.IDPat:
		return eval.SlotPat{Slot: c.slots[p]}, nil
	case *core.ListPat:
		pats := make([]eval.Pat, len(p.Args))
		for i, arg := range p.Args {
			argPat, err := c.patCode(arg)
			if err != nil {
				return nil, err
			}
			pats[i] = argPat
		}
		return eval.ListPat{Pats: pats}, nil
	case *core.LiteralPat:
		return eval.LiteralPat{V: p.Value}, nil
	case *core.TuplePat:
		pats := make([]eval.Pat, len(p.Args))
		for i, arg := range p.Args {
			argPat, err := c.patCode(arg)
			if err != nil {
				return nil, err
			}
			pats[i] = argPat
		}
		return eval.TuplePat{Pats: pats}, nil
	case *core.WildcardPat:
		return eval.WildcardPat{}, nil
	default:
		return nil, &Error{
			Msg: "cannot compile pattern " + pat.Op().String(),
		}
	}
}

// compileRangeList compiles a range-list expression, compiling
// each item's bound expressions.
func (c *compiler) compileRangeList(e *core.RangeList) (eval.Code,
	error,
) {
	items, err := c.compileRangeItems(e)
	if err != nil {
		return nil, err
	}
	return eval.RangeList(items, e.Span), nil
}

// compileRangeItems compiles each range-list item's bound codes.
func (c *compiler) compileRangeItems(e *core.RangeList) (
	[]eval.RangeItem, error,
) {
	items := make([]eval.RangeItem, len(e.Items))
	for i, item := range e.Items {
		ri := eval.RangeItem{Kind: item.Kind}
		if item.Lo != nil {
			lo, err := c.compileExp(item.Lo)
			if err != nil {
				return nil, err
			}
			ri.Lo = lo
		}
		if item.Hi != nil {
			hi, err := c.compileExp(item.Hi)
			if err != nil {
				return nil, err
			}
			ri.Hi = hi
		}
		items[i] = ri
	}
	return items, nil
}

// compileRangeMember compiles "x elem [ranges]" or "x notelem
// [ranges]" to an interval-membership test, so a continuous or
// unbounded range needs no enumeration. It reports false when the
// application is not membership over a range-list literal.
func (c *compiler) compileRangeMember(e *core.Apply) (eval.Code,
	bool, error,
) {
	id, ok := e.Fn.(*core.ID)
	if !ok {
		return nil, false, nil
	}
	var negate bool
	switch id.Pat.Name {
	case opElem:
	case opNotElem:
		negate = true
	default:
		return nil, false, nil
	}
	tup, ok := e.Arg.(*core.Tuple)
	if !ok || len(tup.Args) != 2 {
		return nil, false, nil
	}
	rl, ok := tup.Args[1].(*core.RangeList)
	if !ok {
		return nil, false, nil
	}
	x, err := c.compileExp(tup.Args[0])
	if err != nil {
		return nil, false, err
	}
	items, err := c.compileRangeItems(rl)
	if err != nil {
		return nil, false, err
	}
	return eval.RangeMember(x, items, negate), true, nil
}

func (c *compiler) compileLet(let *core.Let, tail bool) (eval.Code,
	error,
) {
	// lint: sort until '^\t}' where '^\tcase '
	switch d := let.Decl.(type) {
	case *core.NonRecValDecl:
		init, err := c.compileExp(d.Exp)
		if err != nil {
			return nil, err
		}
		pat, err := c.compilePat(d.Pat)
		if err != nil {
			return nil, err
		}
		layout, letCase := c.layout, c.letCase
		if caseExp, ok := letOfPat(d, let.Exp); ok {
			c.letCase = caseExp
		} else {
			c.layout = c.layout.push(core.PatIDs(d.Pat))
		}
		body, err := c.compileBody(let.Exp, tail)
		c.layout, c.letCase = layout, letCase
		if err != nil {
			return nil, err
		}
		return eval.Let(pat, init, body, d.Span), nil
	case *core.OverDecl:
		// An "over name" declaration inside a let introduces an
		// overloaded name but binds nothing at runtime; it is a no-op,
		// so compile the body directly. Its instances ("val inst") are
		// separate NonRecValDecl bindings the body already sees.
		return c.compileBody(let.Exp, tail)
	case *core.RecValDecl:
		var peers []*core.IDPat
		for _, bind := range d.Binds {
			if idPat, ok := bind.Pat.(*core.IDPat); ok {
				c.allocSlot(idPat)
			}
			peers = append(peers, core.PatIDs(bind.Pat)...)
		}
		layout := c.layout
		c.layout = c.layout.push(peers)
		body, err := c.compileBody(let.Exp, tail)
		c.layout = layout
		if err != nil {
			return nil, err
		}
		recPeers := c.recPeers
		c.recPeers = peers
		defer func() { c.recPeers = recPeers }()
		return c.compileRec(d, body)
	default:
		return nil, &Error{
			Msg: "cannot compile " + let.Decl.Op().String(),
		}
	}
}

// letOfPat reports whether a let is the form a let of a pattern
// becomes, "let val v = e in case v of pat => body end", and
// returns the case.
func letOfPat(d *core.NonRecValDecl, body core.Exp) (*core.Case, bool) {
	caseExp, ok := body.(*core.Case)
	if !ok || len(caseExp.Matches) != 1 {
		return nil, false
	}
	id, ok := caseExp.Exp.(*core.ID)
	if !ok || id.Pat != d.Pat {
		return nil, false
	}
	return caseExp, true
}

// compileRec compiles a recursive declaration, giving every
// binding's name its slot before compiling any expression, then
// wrapping the body in a LetRec that patches the closures'
// self-references. Recursive bindings are names (the type
// checker required that), so each pattern is one IDPat.
func (c *compiler) compileRec(d *core.RecValDecl,
	body eval.Code,
) (eval.Code, error) {
	slots := make([]int, len(d.Binds))
	for i, bind := range d.Binds {
		idPat, ok := bind.Pat.(*core.IDPat)
		if !ok {
			return nil, &Error{
				Msg: "cannot compile recursive pattern " +
					bind.Pat.Op().String(),
			}
		}
		slots[i] = c.allocSlot(idPat)
	}
	inits := make([]eval.Code, len(d.Binds))
	for i, bind := range d.Binds {
		init, err := c.compileExp(bind.Exp)
		if err != nil {
			return nil, err
		}
		inits[i] = init
	}
	return eval.LetRec(slots, inits, body), nil
}

// allocSlot returns the frame slot of a variable, allocating one
// on first use.
func (c *compiler) allocSlot(pat *core.IDPat) int {
	if slot, ok := c.slots[pat]; ok {
		return slot
	}
	slot := c.nSlots
	c.nSlots++
	c.slots[pat] = slot
	return slot
}
