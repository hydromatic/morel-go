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

package parse

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/hydromatic/morel-go/internal/ast"
)

// Dump returns a parenthesized S-expression rendering of a parse
// tree, the Sys.parseTree output format, which is morel-java's.
//
// Each node is "(kind child ...)", where kind is the name of the
// node's kind in camel case ("intLiteral", "recordSelector",
// "consPat"). Every child is itself a node, except for names
// ("(id x)", "(namedType list (namedType int))"), the values of
// literals, and the labels of records. A name or label that is not
// a plain identifier is in back-ticks, and a string or character is
// written as a literal, with escapes, so that a dump is one line. A
// node is never rendered as its source text; a kind of node that
// the dumper does not know is an error (it panics).
func Dump(node ast.Node) string {
	var b strings.Builder
	dump(&b, node)
	return b.String()
}

// open writes "(kind".
func open(b *strings.Builder, kind string) {
	b.WriteString("(" + kind)
}

// arg writes a child node, preceded by a space, if it is not nil.
func arg(b *strings.Builder, node ast.Node) {
	if isNil(node) {
		return
	}
	b.WriteString(" ")
	dump(b, node)
}

// isNil reports whether a node is absent: nil, or a nil pointer in
// an interface.
func isNil(node ast.Node) bool {
	if node == nil {
		return true
	}
	// lint: sort until '^\t}' where '^\tcase '
	switch n := node.(type) {
	case *ast.Fn:
		return n == nil
	case *ast.IDPat:
		return n == nil
	}
	return false
}

// args writes child nodes, each preceded by a space.
func args[T ast.Node](b *strings.Builder, nodes []T) {
	for _, n := range nodes {
		arg(b, n)
	}
}

// name writes a name, preceded by a space, in back-ticks if it is
// not a plain identifier.
func name(b *strings.Builder, s string) {
	b.WriteString(" " + QuoteIdent(s))
}

// leaf writes "(kind name)".
func leaf(b *strings.Builder, kind, s string) {
	b.WriteString("(" + kind)
	name(b, s)
	b.WriteString(")")
}

// labeled writes " (label node)".
func labeled(b *strings.Builder, label string, node ast.Node) {
	b.WriteString(" (" + QuoteIdent(label))
	arg(b, node)
	b.WriteString(")")
}

// camel converts a snake-case name, such as "not_elem", to camel
// case, "notElem".
func camel(s string) string {
	words := strings.Split(s, "_")
	for i := 1; i < len(words); i++ {
		if words[i] != "" {
			words[i] = strings.ToUpper(words[i][:1]) + words[i][1:]
		}
	}
	return strings.Join(words, "")
}

func dump(b *strings.Builder, node ast.Node) {
	if dumpExpr(b, node) || dumpQuery(b, node) || dumpPat(b, node) ||
		dumpType(b, node) || dumpDecl(b, node) {
		return
	}
	panic(fmt.Sprintf("dump: unknown node %T", node))
}

func dumpExpr(b *strings.Builder, node ast.Node) bool {
	// lint: sort until '^\t}' where '^\tcase '
	switch n := node.(type) {
	case *ast.AnnotatedExp:
		open(b, "annotatedExp")
		arg(b, n.Exp)
		arg(b, n.Type)
	case *ast.Apply:
		open(b, "apply")
		arg(b, n.Fn)
		arg(b, n.Arg)
	case *ast.Attribute:
		open(b, "attribute")
		b.WriteString(" " + n.Kind.Marker() + n.Name)
		arg(b, n.Payload)
		arg(b, n.TypePayload)
	case *ast.AttributedExp:
		open(b, "attributedExp")
		arg(b, n.Exp)
		args(b, n.Attrs)
	case *ast.Case:
		open(b, "case")
		arg(b, n.Exp)
		args(b, n.Matches)
	case *ast.Cast:
		if n.Opt {
			open(b, "asOpt")
		} else {
			open(b, "as")
		}
		arg(b, n.Exp)
		arg(b, n.Type)
	case *ast.CheckExp:
		// "e check c1 check c2" is one node with two checks, as in
		// morel-java; "(e check c1) check c2" is two.
		var checks []*ast.Fn
		e := ast.Expr(n)
		for {
			c, ok := e.(*ast.CheckExp)
			if !ok || c.Span().Start != n.Span().Start {
				break
			}
			checks = append(c.Checks, checks...)
			e = c.Exp
		}
		open(b, "checkExp")
		arg(b, e)
		args(b, checks)
	case *ast.Elements:
		open(b, "elements")
	case *ast.Fn:
		open(b, "fn")
		args(b, n.Matches)
	case *ast.ID:
		dumpID(b, n)
		return true
	case *ast.If:
		open(b, "if")
		arg(b, n.Cond)
		arg(b, n.IfTrue)
		arg(b, n.IfFalse)
	case *ast.InfixCall:
		if n.Kind == ast.OverOp {
			open(b, "aggregate")
		} else {
			open(b, camel(n.Kind.String()))
		}
		arg(b, n.A0)
		arg(b, n.A1)
	case *ast.Let:
		open(b, "let")
		args(b, n.Decls)
		arg(b, n.Exp)
	case *ast.ListExp:
		open(b, "list")
		args(b, n.Args)
	case *ast.Literal:
		dumpLiteral(b, n.Kind, n.Value)
		return true
	case *ast.Match:
		open(b, "match")
		arg(b, n.Pat)
		arg(b, n.Exp)
	case *ast.PrefixCall:
		open(b, camel(n.Kind.String()))
		arg(b, n.A)
	case *ast.Raise:
		open(b, "raise")
		arg(b, n.E)
	case *ast.RangeList:
		open(b, "rangeList")
		for _, item := range n.Items {
			b.WriteString(" (rangeListItem " + rangeKinds[item.Kind])
			arg(b, item.Lo)
			arg(b, item.Hi)
			b.WriteString(")")
		}
	case *ast.Record:
		dumpRecord(b, n)
	case *ast.RecordSelector:
		open(b, "recordSelector")
		name(b, n.Name)
		if n.Safe {
			b.WriteString(" safe")
		}
	case *ast.Tuple:
		open(b, "tuple")
		args(b, n.Args)
	case *ast.TypeStringExp:
		open(b, "typeString")
		arg(b, n.Exp)
	default:
		return false
	}
	b.WriteString(")")
	return true
}

// dumpID writes an identifier: "(id x)", or for the keywords and
// sections that are identifiers in this parser, morel-java's node
// ("(current)", "(opSection +)").
func dumpID(b *strings.Builder, n *ast.ID) {
	if op, isOp := strings.CutPrefix(n.Name, "op "); isOp {
		leaf(b, "opSection", op)
		return
	}
	if n.Keyword {
		b.WriteString("(" + n.Name + ")")
		return
	}
	leaf(b, "id", n.Name)
}

// implicitLabel is the label of a record field written without one:
// "x" for "{x}", "a" for "{r.a}". It is "_" if the expression implies
// none, as morel-java's AstBuilder.implicitLabelOpt says.
func implicitLabel(e ast.Expr) string {
	// lint: sort until '^\t}' where '^\tcase '
	switch e := e.(type) {
	case *ast.Apply:
		if s, ok := e.Fn.(*ast.RecordSelector); ok {
			return s.Name
		}
	case *ast.Elements:
		return "elements"
	case *ast.ID:
		return e.Name
	case *ast.InfixCall:
		if e.Kind == ast.OverOp {
			return implicitLabel(e.A0)
		}
	case *ast.Record:
		if e.Base != nil {
			return implicitLabel(e.Base)
		}
	}
	return "_"
}

// rangeKinds are the names of the kinds of range-list item.
var rangeKinds = map[ast.RangeKind]string{
	ast.RangeAll:         "all",
	ast.RangeAtLeast:     "atLeast",
	ast.RangeAtMost:      "atMost",
	ast.RangeClosed:      "closed",
	ast.RangeClosedOpen:  "closedOpen",
	ast.RangeGreaterThan: "greaterThan",
	ast.RangeLessThan:    "lessThan",
	ast.RangeOpen:        "open",
	ast.RangeOpenClosed:  "openClosed",
	ast.RangePoint:       "point",
}

func dumpRecord(b *strings.Builder, n *ast.Record) {
	open(b, "record")
	arg(b, n.Base)
	for _, f := range n.Fields {
		label := f.Label
		if label == "" {
			// A field written "{x}" has no label of its own; it is "x".
			label = implicitLabel(f.Exp)
		}
		labeled(b, label, f.Exp)
	}
	for _, m := range n.Modifiers {
		dumpModifier(b, m)
	}
}

// dumpModifier writes " (kind verbs arg ...)".
func dumpModifier(b *strings.Builder, m ast.Modifier) {
	// lint: sort until '^\t}' where '^\tcase '
	switch m := m.(type) {
	case *ast.AllModifier:
		b.WriteString(" (allModifier " + m.Verbs())
		arg(b, m.Exp)
	case *ast.AssignModifier:
		b.WriteString(" (assignModifier " + m.Verbs())
		for _, f := range m.Fields {
			labeled(b, f.Label, f.Exp)
		}
	case *ast.RemoveModifier:
		b.WriteString(" (removeModifier " + m.Verbs())
		for _, label := range m.Labels {
			name(b, label.Name)
		}
	case *ast.RenameModifier:
		b.WriteString(" (renameModifier rename")
		for _, pair := range m.Pairs {
			b.WriteString(" (" + QuoteIdent(pair.To.Name))
			name(b, pair.From.Name)
			b.WriteString(")")
		}
	default:
		panic(fmt.Sprintf("dump: unknown modifier %T", m))
	}
	b.WriteString(")")
}

func dumpQuery(b *strings.Builder, node ast.Node) bool {
	// lint: sort until '^\t}' where '^\tcase '
	switch n := node.(type) {
	case *ast.ComputeStep:
		open(b, "compute")
		arg(b, n.Exp)
	case *ast.DistinctStep:
		open(b, "distinct")
	case *ast.From:
		open(b, camel(n.Kind.String()))
		for i := 0; i < len(n.Steps); i++ {
			g, isGroup := n.Steps[i].(*ast.GroupStep)
			var c *ast.ComputeStep
			if isGroup && i+1 < len(n.Steps) {
				c, _ = n.Steps[i+1].(*ast.ComputeStep)
			}
			if c == nil {
				arg(b, n.Steps[i])
				continue
			}
			// "group e compute a" is one step, as in morel-java.
			b.WriteString(" (group")
			binder(b, g.Binder)
			arg(b, g.Exp)
			arg(b, c.Exp)
			b.WriteString(")")
			i++
		}
	case *ast.GroupStep:
		open(b, "group")
		binder(b, n.Binder)
		arg(b, n.Exp)
	case *ast.IntoStep:
		open(b, "into")
		arg(b, n.Exp)
	case *ast.OrderStep:
		open(b, "order")
		arg(b, n.Exp)
	case *ast.RequireStep:
		open(b, "require")
		arg(b, n.Exp)
	case *ast.Scan:
		dumpScan(b, n)
	case *ast.SetOpStep:
		open(b, camel(n.Kind.String()))
		if n.Distinct {
			b.WriteString(" distinct")
		}
		args(b, n.Exps)
	case *ast.SkipStep:
		open(b, "skip")
		arg(b, n.Exp)
	case *ast.TakeStep:
		open(b, "take")
		arg(b, n.Exp)
	case *ast.ThroughStep:
		open(b, "through")
		arg(b, n.Pat)
		arg(b, n.Exp)
	case *ast.UnorderStep:
		open(b, "unorder")
	case *ast.WhereStep:
		open(b, "where")
		arg(b, n.Exp)
	case *ast.YieldAllStep:
		open(b, "yieldAll")
		binder(b, n.Binder)
		arg(b, n.Exp)
	case *ast.YieldStep:
		open(b, "yield")
		binder(b, n.Binder)
		arg(b, n.Exp)
	default:
		return false
	}
	b.WriteString(")")
	return true
}

// binder writes " (id name)" for a step's binder, if it has one.
func binder(b *strings.Builder, s string) {
	if s != "" {
		b.WriteString(" (id")
		name(b, s)
		b.WriteString(")")
	}
}

func dumpScan(b *strings.Builder, n *ast.Scan) {
	switch n.Join {
	case ast.LeftJoinOp, ast.RightJoinOp, ast.FullJoinOp:
		open(b, camel(n.Join.String()))
	default:
		open(b, "scan")
	}
	arg(b, n.Pat)
	if n.Kind == ast.ScanEq {
		b.WriteString(" (fromEq")
		arg(b, n.Exp)
		b.WriteString(")")
	} else {
		arg(b, n.Exp)
	}
	arg(b, n.On)
}

func dumpPat(b *strings.Builder, node ast.Node) bool {
	// lint: sort until '^\t}' where '^\tcase '
	switch n := node.(type) {
	case *ast.AnnotatedPat:
		open(b, "annotatedPat")
		arg(b, n.Pat)
		arg(b, n.Type)
	case *ast.AsPat:
		open(b, "asPat")
		b.WriteString(" (idPat")
		name(b, n.Name)
		b.WriteString(")")
		arg(b, n.Pat)
	case *ast.ConPat:
		if n.Arg == nil {
			open(b, "con0Pat")
		} else {
			open(b, "conPat")
		}
		b.WriteString(" (id")
		name(b, n.Name)
		b.WriteString(")")
		arg(b, n.Arg)
	case *ast.ConsPat:
		open(b, "consPat")
		arg(b, n.A0)
		arg(b, n.A1)
	case *ast.IDPat:
		// lint: sort until '^\t\t}' where '^\t\tcase '
		switch n.Name {
		case "false", "true":
			b.WriteString("(boolLiteralPat " + n.Name + ")")
		case "nil":
			b.WriteString("(listPat)")
		default:
			leaf(b, "idPat", n.Name)
		}
		return true
	case *ast.ListPat:
		open(b, "listPat")
		args(b, n.Args)
	case *ast.LiteralPat:
		dumpLiteral(b, n.Kind, n.Value)
		return true
	case *ast.RecordPat:
		// The fields are in label order, as morel-java keeps them.
		fields := slices.Clone(n.Fields)
		slices.SortStableFunc(fields, func(x, y ast.PatField) int {
			// lint: sort until '^\t\t\t}' where '^\t\t\tcase '
			switch {
			case ast.LabelLess(x.Label, y.Label):
				return -1
			case ast.LabelLess(y.Label, x.Label):
				return 1
			default:
				return 0
			}
		})
		open(b, "recordPat")
		for _, f := range fields {
			labeled(b, f.Label, f.Pat)
		}
		if n.Ellipsis {
			b.WriteString(" ...")
		}
	case *ast.TuplePat:
		open(b, "tuplePat")
		args(b, n.Args)
	case *ast.WildcardPat:
		open(b, "wildcardPat")
	default:
		return false
	}
	b.WriteString(")")
	return true
}

func dumpType(b *strings.Builder, node ast.Node) bool {
	// lint: sort until '^\t}' where '^\tcase '
	switch n := node.(type) {
	case *ast.AttributedType:
		open(b, "attributedType")
		arg(b, n.Type)
		args(b, n.Attrs)
	case *ast.CheckedType:
		open(b, "checkedType")
		arg(b, n.Type)
		args(b, n.Checks)
	case *ast.ExpressionType:
		open(b, "expressionType")
		arg(b, n.Exp)
	case *ast.FnType:
		open(b, "functionType")
		arg(b, n.Param)
		arg(b, n.Result)
	case *ast.NamedType:
		open(b, "namedType")
		name(b, n.Name)
		args(b, n.Args)
	case *ast.RecordType:
		open(b, "recordType")
		for _, f := range n.Fields {
			labeled(b, f.Label, f.Type)
		}
	case *ast.TupleType:
		open(b, "tupleType")
		args(b, n.Args)
	case *ast.TyVar:
		b.WriteString("(tyVar " + n.Name + ")")
		return true
	default:
		return false
	}
	b.WriteString(")")
	return true
}

func dumpDecl(b *strings.Builder, node ast.Node) bool {
	// lint: sort until '^\t}' where '^\tcase '
	switch n := node.(type) {
	case *ast.AttributedDecl:
		open(b, "attributedDecl")
		arg(b, n.Decl)
		args(b, n.Attrs)
	case *ast.DatatypeDecl:
		open(b, "datatypeDecl")
		for i := range n.Binds {
			dumpDatatypeBind(b, "datatypeBind", &n.Binds[i])
		}
	case *ast.FloatingAttrDecl:
		open(b, "floatingAttrDecl")
		arg(b, n.Attr)
	case *ast.FunBind:
		open(b, "funBind")
		args(b, n.Matches)
	case *ast.FunDecl:
		open(b, "funDecl")
		args(b, n.Binds)
	case *ast.FunMatch:
		open(b, "funMatch")
		name(b, n.Name)
		args(b, n.Pats)
		arg(b, n.ReturnType)
		arg(b, n.Exp)
	case *ast.OverDecl:
		open(b, "overDecl")
		arg(b, n.Pat)
	case *ast.SignatureDecl:
		open(b, "signatureDecl")
		for _, bind := range n.Binds {
			b.WriteString(" (signatureBind")
			idNode(b, bind.Name)
			for _, spec := range bind.Specs {
				dumpSpec(b, spec)
			}
			b.WriteString(")")
		}
	case *ast.TypeDecl:
		open(b, "typeDecl")
		for _, bind := range n.Binds {
			b.WriteString(" (typeBind")
			tyVars(b, bind.TyVars)
			idNode(b, bind.Name)
			arg(b, bind.Type)
			args(b, bind.Checks)
			b.WriteString(")")
		}
	case *ast.ValBind:
		open(b, "valBind")
		arg(b, n.Pat)
		arg(b, n.Exp)
	case *ast.ValDecl:
		open(b, "valDecl")
		args(b, n.Binds)
	default:
		return false
	}
	b.WriteString(")")
	return true
}

// idNode writes " (id name)".
func idNode(b *strings.Builder, s string) {
	b.WriteString(" ")
	leaf(b, "id", s)
}

// tyVars writes " (tyVar 'a)" for each type variable.
func tyVars(b *strings.Builder, names []string) {
	for _, tv := range names {
		b.WriteString(" (tyVar " + tv + ")")
	}
}

// dumpDatatypeBind writes " (kind tyVars (id name) (tyCon ...) ...)".
func dumpDatatypeBind(b *strings.Builder, kind string,
	bind *ast.DatatypeBind,
) {
	b.WriteString(" (" + kind)
	tyVars(b, bind.TyVars)
	idNode(b, bind.Name)
	for _, c := range bind.Cons {
		b.WriteString(" (tyCon")
		idNode(b, c.Name)
		arg(b, c.Of)
		b.WriteString(")")
	}
	b.WriteString(")")
}

// dumpSpec writes a signature's specification, wrapped in
// "(attributedSpec ...)" if it has attributes.
func dumpSpec(b *strings.Builder, spec ast.SigSpec) {
	if spec.Kind == ast.FloatingAttrDeclOp {
		b.WriteString(" (floatingAttrSpec")
		args(b, spec.Attrs)
		b.WriteString(")")
		return
	}
	if len(spec.Attrs) > 0 {
		b.WriteString(" (attributedSpec")
	}
	// lint: sort until '^\t}' where '^\tcase '
	switch spec.Kind {
	case ast.DatatypeDeclOp:
		dumpDatatypeBind(b, "specDatatype", spec.Bind)
	case ast.ExceptionSpecOp:
		b.WriteString(" (specException")
		idNode(b, spec.Name)
		arg(b, spec.Type)
		b.WriteString(")")
	case ast.TypeDeclOp:
		b.WriteString(" (specType")
		tyVars(b, spec.TyVars)
		idNode(b, spec.Name)
		arg(b, spec.Type)
		b.WriteString(")")
	case ast.ValDeclOp:
		b.WriteString(" (specVal")
		idNode(b, spec.Name)
		arg(b, spec.Type)
		b.WriteString(")")
	default:
		panic(fmt.Sprintf("dump: unknown specification %v", spec.Kind))
	}
	if len(spec.Attrs) > 0 {
		args(b, spec.Attrs)
		b.WriteString(")")
	}
}

// dumpLiteral writes a literal: a number as it was written, a
// string or character as a literal, with escapes.
func dumpLiteral(b *strings.Builder, kind ast.Op, value string) {
	open(b, camel(kind.String()))
	// lint: sort until '^\t}' where '^\tcase '
	switch kind {
	case ast.CharLiteralOp, ast.CharLiteralPatOp:
		b.WriteString(` #"` + escapeString(value) + `"`)
	case ast.StringLiteralOp, ast.StringLiteralPatOp:
		b.WriteString(` "` + escapeString(value) + `"`)
	case ast.UnitLiteralOp:
	default:
		b.WriteString(" " + value)
	}
	b.WriteString(")")
}

// escapeString escapes a string's characters the way they appear
// inside a string literal.
func escapeString(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// A byte that is not UTF-8, such as the one "\128" makes,
			// is a character of its own.
			r = rune(s[i])
		}
		b.WriteString(CharToString(r))
		i += size
	}
	return b.String()
}
