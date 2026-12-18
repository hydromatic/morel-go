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

package parse_test

import (
	"testing"

	"github.com/hydromatic/morel-go/internal/parse"
)

func checkExpr(t *testing.T, src, want string) {
	t.Helper()
	e, err := parse.Expr("stdIn", src)
	if err != nil {
		t.Fatalf("Expr(%q): %v", src, err)
	}
	if got := parse.Dump(e); got != want {
		t.Errorf("Expr(%q):\n got %s\nwant %s",
			src, got, want)
	}
}

func TestParseAtoms(t *testing.T) {
	checkExpr(t, "1", "(intLiteral 1)")
	checkExpr(t, "~1", "(intLiteral ~1)")
	checkExpr(t, "1.5", "(realLiteral 1.5)")
	checkExpr(t, `"ab"`, `(stringLiteral "ab")`)
	checkExpr(t, `"a\nb"`, `(stringLiteral "a\nb")`)
	checkExpr(t, `#"a"`, `(charLiteral #"a")`)
	checkExpr(t, "x", "(id x)")
}

func TestParseApply(t *testing.T) {
	checkExpr(t, "f 1", "(apply (id f) (intLiteral 1))")
	checkExpr(t, "f 1 2",
		"(apply (apply (id f) (intLiteral 1)) (intLiteral 2))")
}

func TestParseExprErrors(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"", "stdIn:1.1: expected expression, found EOF"},
		{
			"1 +",
			"stdIn:1.4: expected expression, found EOF",
		},
		// An application's argument must be atomic, and "~x" is
		// not: "f ~x" needs "f (~x)". ("f ~1" is fine -- a negative
		// literal is one token.)
		{
			"f ~x",
			"stdIn:1.3: expected EOF, found ~",
		},
	} {
		_, err := parse.Expr("stdIn", tc.src)
		if err == nil {
			t.Fatalf("Expr(%q): expected error", tc.src)
		}
		if err.Error() != tc.want {
			t.Errorf("Expr(%q):\n got %q\nwant %q",
				tc.src, err.Error(), tc.want)
		}
	}
}

func TestParseBrackets(t *testing.T) {
	checkExpr(t, "()", "(unitLiteral)")
	checkExpr(t, "(1)", "(intLiteral 1)")
	checkExpr(t, "(1, 2)",
		"(tuple (intLiteral 1) (intLiteral 2))")
	checkExpr(t, "f (1, 2)",
		"(apply (id f) (tuple (intLiteral 1) (intLiteral 2)))")
	checkExpr(t, "[]", "(list)")
	checkExpr(t, "[1, 2]",
		"(list (intLiteral 1) (intLiteral 2))")
	checkExpr(t, "[[1], []]",
		"(list (list (intLiteral 1)) (list))")
}

func TestParseRecords(t *testing.T) {
	checkExpr(t, "{a = 1, b = 2}",
		"(record (a (intLiteral 1)) (b (intLiteral 2)))")
	// Fields keep source order.
	checkExpr(t, "{b = 2, a = 1}",
		"(record (b (intLiteral 2)) (a (intLiteral 1)))")
	// An implicit label is empty until resolution.
	checkExpr(t, "{x, a = 1}",
		"(record (x (id x)) (a (intLiteral 1)))")
	checkExpr(t, "{}", "(record)")
}

// TestParseRecordModifiers covers the modifier grammar. Each dump
// shows the base the modifiers apply to, then the modifiers.
func TestParseRecordModifiers(t *testing.T) {
	checkExpr(t, "{r replace a = 1}",
		"(record (id r) (assignModifier replace (a "+
			"(intLiteral 1))))")
	// Modifiers chain, and each takes a list.
	checkExpr(t, "{r extend a = 1, b = 2 remove c, d}",
		"(record (id r) (assignModifier extend (a "+
			"(intLiteral 1)) (b (intLiteral 2))) "+
			"(removeModifier remove c d))")
	// "or" pairs the verb with the case it does not name.
	checkExpr(t, "{r extend or replace a = 1}",
		"(record (id r) (assignModifier extend or replace (a "+
			"(intLiteral 1))))")
	checkExpr(t, "{r extend or skip a = 1}",
		"(record (id r) (assignModifier extend or skip (a "+
			"(intLiteral 1))))")
	checkExpr(t, "{r replace or skip a = 1}",
		"(record (id r) (assignModifier replace or skip (a "+
			"(intLiteral 1))))")
	checkExpr(t, "{r remove or skip a}",
		"(record (id r) (removeModifier remove or skip a))")
	// "lenient" goes between the verb and "or skip".
	checkExpr(t, "{r replace lenient or skip a = 1}",
		"(record (id r) (assignModifier replace lenient or skip "+
			"(a (intLiteral 1))))")
	checkExpr(t, "{r extend or replace lenient a = 1}",
		"(record (id r) "+
			"(assignModifier extend or replace lenient (a "+
			"(intLiteral 1))))")
	// "all" takes an expression, not a list of assignments.
	checkExpr(t, "{r replace all s}",
		"(record (id r) (allModifier replace all (id s)))")
	// "all" followed by "=" is a label, not the keyword.
	checkExpr(t, "{r replace all = 1}",
		"(record (id r) (assignModifier replace (all "+
			"(intLiteral 1))))")
	// "rename" pairs the new label with the old one.
	checkExpr(t, "{r rename b = a, 2 = 1}",
		"(record (id r) (renameModifier rename (b a) (2 1)))")
	// A quoted label may be a reserved word.
	checkExpr(t, "{r remove `val`}",
		"(record (id r) (removeModifier remove `val`))")
	// Whether the modifiers have a base to apply to is not a
	// question for the grammar; the type resolver reports it.
	checkExpr(t, "{a = 1 remove b}",
		"(record (a (intLiteral 1)) (removeModifier remove b))")
	checkExpr(t, "{a, b remove c}",
		"(record (a (id a)) (b (id b)) (removeModifier remove c))")
	checkExpr(t, "{remove b}", "(record (removeModifier remove b))")
}

func TestParseRecordModifierErrors(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		// Only "skip" and "replace" follow "extend or".
		{
			"{r extend or remove a = 1}",
			"stdIn:1.14-1.20: expected skip or replace, " +
				"found remove",
		},
		{
			"{r replace or remove a}",
			"stdIn:1.15-1.21: expected skip, found remove",
		},
		// "remove" and "rename" take labels, not expressions.
		{
			"{r remove f x}",
			"stdIn:1.13: expected }, found identifier",
		},
		{
			"{r rename b = 1 + 2}",
			"stdIn:1.17: expected }, found +",
		},
		{
			"{r remove 1 + 2}",
			"stdIn:1.13: expected }, found +",
		},
	} {
		_, err := parse.Expr("stdIn", tc.src)
		if err == nil {
			t.Fatalf("Expr(%q): expected error", tc.src)
		}
		if err.Error() != tc.want {
			t.Errorf("Expr(%q):\n got %q\nwant %q",
				tc.src, err.Error(), tc.want)
		}
	}
}

// TestParseAttributes covers the expression attribute "[@a]",
// which attaches to the atom before it.
func TestParseAttributes(t *testing.T) {
	checkExpr(t, "1 [@a]",
		"(attributedExp (intLiteral 1) (attribute @a))")
	// Attributes stack on the same atom, in source order.
	checkExpr(t, "1 [@a] [@b]",
		"(attributedExp (intLiteral 1) (attribute @a) "+
			"(attribute @b))")
	// The payload is an expression.
	checkExpr(t, "1 [@since 42]",
		"(attributedExp (intLiteral 1) (attribute @since "+
			"(intLiteral 42)))")
	// ... or a type, after ":".
	checkExpr(t, "1 [@a: int]",
		"(attributedExp (intLiteral 1) (attribute @a "+
			"(namedType int)))")
	// A name may be dotted.
	checkExpr(t, "1 [@foo.bar]",
		"(attributedExp (intLiteral 1) (attribute @foo.bar))")
	// It binds at atom level: the 2, not the sum.
	checkExpr(t, "1 + 2 [@a]",
		"(plus (intLiteral 1) (attributedExp (intLiteral 2) "+
			"(attribute @a)))")
	// Parentheses widen its scope.
	checkExpr(t, "(1 + 2) [@a]",
		"(attributedExp (plus (intLiteral 1) (intLiteral 2)) "+
			"(attribute @a))")
	// In an application it takes the argument, not the call.
	checkExpr(t, "f x [@a]",
		"(apply (id f) (attributedExp (id x) (attribute @a)))")
	checkExpr(t, "(f x) [@a]",
		"(attributedExp (apply (id f) (id x)) (attribute @a))")
	// It follows a selection, so it takes the whole of "x.a".
	checkExpr(t, "x.a [@b]",
		"(attributedExp (apply (recordSelector a) (id x)) "+
			"(attribute @b))")
	// A list literal is an atom.
	checkExpr(t, "[1, 2] [@a]",
		"(attributedExp (list (intLiteral 1) (intLiteral 2)) "+
			"(attribute @a))")
	// "[@" only opens an attribute where "[" and "@" abut; "@"
	// remains the append operator.
	checkExpr(t, "[1] @ [2]",
		"(at (list (intLiteral 1)) (list (intLiteral 2)))")
}

// TestParseDeclAttributes covers "[@@a]" on a declaration, which
// may stand before it, after it, or both, and "[@@@a]", which
// stands alone.
func TestParseDeclAttributes(t *testing.T) {
	checkDecl(t, "val x = 1 [@@a]",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@a))")
	checkDecl(t, "val x = 1 [@@a] [@@b]",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@a) (attribute @@b))")
	checkDecl(t, "fun f x = x [@@inline]",
		"(attributedDecl (funDecl (funBind (funMatch f "+
			"(idPat x) (id x)))) (attribute @@inline))")
	// A leading attribute is accepted, as in OCaml ...
	checkDecl(t, "[@@a] val x = 1",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@a))")
	// ... and leading and trailing keep source order.
	checkDecl(t, "[@@a] val x = 1 [@@b]",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@a) (attribute @@b))")
	// A payload may be a type.
	checkDecl(t, "val x = 1 [@@a: int list]",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@a (namedType list "+
			"(namedType int))))")
	// "[@@" does not take the expression's "[@": the trailing
	// attribute here is the declaration's, not the 2's.
	checkDecl(t, "val x = 1 * 2 [@@a]",
		"(attributedDecl (valDecl (valBind (idPat x) (times "+
			"(intLiteral 1) (intLiteral 2)))) (attribute @@a))")
	// A floating attribute stands alone.
	checkDecl(t, "[@@@a]", "(floatingAttrDecl (attribute @@@a))")
	checkDecl(t, "[@@@warning 32]",
		"(floatingAttrDecl (attribute @@@warning "+
			"(intLiteral 32)))")
	checkDecl(t, "[@@@a.b.c]",
		"(floatingAttrDecl (attribute @@@a.b.c))")
	checkDecl(t, "[@@@a: int -> string]",
		"(floatingAttrDecl (attribute @@@a (functionType "+
			"(namedType int) (namedType string))))")
}

// TestParseDocComments covers "(** text *)", which is sugar for
// "[@@doc \"text\"]" on the declaration that follows.
func TestParseDocComments(t *testing.T) {
	checkDecl(t, "(** Hello world. *) val x = 1",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@doc "+
			`(stringLiteral " Hello world. ")))`)
	// A doc comment comes before an attribute written out.
	checkDecl(t, "(** doc *) val x = 1 [@@a]",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@doc "+
			`(stringLiteral " doc ")) (attribute @@a))`)
	// A comment nested in a doc comment is captured verbatim, to
	// any depth, and does not end it.
	checkDecl(t, "(** outer (* one (* two *) *) end *) val x = 1",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@doc "+
			`(stringLiteral " outer (* one (* two *) *) end ")))`)
	// A line comment inside one runs to the end of the line, and
	// the newline is part of the text.
	checkDecl(t, "(** outer (*) line\n  rest *) val x = 1",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@doc "+
			`(stringLiteral " outer (*) line\n  rest ")))`)
	// Each line loses its leading whitespace and one asterisk, but
	// keeps what follows the asterisk.
	checkDecl(t, "(** First line\n * Second line *) val x = 1",
		"(attributedDecl (valDecl (valBind (idPat x) "+
			"(intLiteral 1))) (attribute @@doc "+
			`(stringLiteral " First line\n Second line ")))`)
	// "(**)" and "(***)" are ordinary comments, not doc comments.
	checkDecl(t, "(**) val x = 1",
		"(valDecl (valBind (idPat x) (intLiteral 1)))")
	checkDecl(t, "(***) val x = 1",
		"(valDecl (valBind (idPat x) (intLiteral 1)))")
	// A doc comment before anything but a declaration is a
	// comment like any other.
	checkExpr(t, "(** doc *) 1 + 2",
		"(plus (intLiteral 1) (intLiteral 2))")
}

// TestParseTypeAttributes covers "[@a]" on a type, which binds at
// atom level, and attributes on signature specifications, which
// show through the unparser because a signature dumps as source.
func TestParseTypeAttributes(t *testing.T) {
	checkDecl(t, "type distance = real [@unit]",
		"(typeDecl (typeBind (id distance) (attributedType "+
			"(namedType real) (attribute @unit))))")
	// It binds tighter than "->", so it takes the result type; the
	// parentheses in the rendering say so.
	checkDecl(t, "type t = int -> int [@a]",
		"(typeDecl (typeBind (id t) (functionType "+
			"(namedType int) (attributedType (namedType int) "+
			"(attribute @a)))))")
	checkDecl(t, "val x : int [@a] = 1",
		"(valDecl (valBind (annotatedPat (idPat x) "+
			"(attributedType (namedType int) (attribute @a))) "+
			"(intLiteral 1)))")
	// Specifications carry attributes, and a doc comment above one
	// desugars as it does on a declaration.
	checkDecl(t, "signature S = sig val x : int [@@a] end",
		"(signatureDecl (signatureBind (id S) (attributedSpec "+
			"(specVal (id x) (namedType int)) (attribute @@a))))")
	checkDecl(t, "signature S = sig (** doc *) val x : int end",
		"(signatureDecl (signatureBind (id S) (attributedSpec "+
			"(specVal (id x) (namedType int)) (attribute @@doc "+
			`(stringLiteral " doc ")))))`)
	checkDecl(t,
		"signature S = sig (** d *) val x : int [@@a] [@@b] end",
		"(signatureDecl (signatureBind (id S) (attributedSpec "+
			"(specVal (id x) (namedType int)) (attribute @@doc "+
			`(stringLiteral " d ")) (attribute @@a) `+
			"(attribute @@b))))")
	checkDecl(t, "signature S = sig type t [@@a] exception E [@@b] end",
		"(signatureDecl (signatureBind (id S) (attributedSpec "+
			"(specType (id t)) (attribute @@a)) (attributedSpec "+
			"(specException (id E)) (attribute @@b))))")
	// A floating attribute is a specification of its own.
	checkDecl(t, "signature S = sig [@@@a] val x : int end",
		"(signatureDecl (signatureBind (id S) (floatingAttrSpec "+
			"(attribute @@@a)) (specVal (id x) (namedType int))))")
	checkDecl(t,
		`signature S = sig [@@@description "doc"] val x : int end`,
		"(signatureDecl (signatureBind (id S) (floatingAttrSpec "+
			`(attribute @@@description (stringLiteral "doc"))) `+
			"(specVal (id x) (namedType int))))")
}

func TestParseSelectors(t *testing.T) {
	checkExpr(t, "#a", "(recordSelector a)")
	checkExpr(t, "x.a", "(apply (recordSelector a) (id x))")
	checkExpr(t, "x.a.b",
		"(apply (recordSelector b) (apply (recordSelector a) "+
			"(id x)))")
	checkExpr(t, `Sys.parseTree "x"`,
		"(apply (apply (recordSelector parseTree) (id Sys)) "+
			`(stringLiteral "x"))`)
}

func TestParseOperators(t *testing.T) {
	checkExpr(t, "1 + 2 * 3",
		"(plus (intLiteral 1) (times (intLiteral 2) "+
			"(intLiteral 3)))")
	checkExpr(t, "1 - 2 - 3",
		"(minus (minus (intLiteral 1) (intLiteral 2)) "+
			"(intLiteral 3))")
	checkExpr(t, "1 div 2 mod 3",
		"(mod (div (intLiteral 1) (intLiteral 2)) (intLiteral 3))")
	checkExpr(t, "x ^ y ^ z",
		"(caret (caret (id x) (id y)) (id z))")
	checkExpr(t, "f x + g y",
		"(plus (apply (id f) (id x)) (apply (id g) (id y)))")
	checkExpr(t, "1 < 2", "(lt (intLiteral 1) (intLiteral 2))")
	checkExpr(t, "1 = 2", "(eq (intLiteral 1) (intLiteral 2))")
	checkExpr(t, "x elem xs", "(elem (id x) (id xs))")
	checkExpr(t, "x notelem xs", "(notElem (id x) (id xs))")
	checkExpr(t, "f o g o h",
		"(compose (compose (id f) (id g)) (id h))")
	checkExpr(t, "a andalso b orelse c",
		"(orelse (andalso (id a) (id b)) (id c))")
	checkExpr(t, "a implies b", "(implies (id a) (id b))")
}

func TestParseRightAssociative(t *testing.T) {
	checkExpr(t, "1 :: 2 :: xs",
		"(cons (intLiteral 1) (cons (intLiteral 2) (id xs)))")
	checkExpr(t, "[1] @ [2] @ [3]",
		"(at (list (intLiteral 1)) (at (list (intLiteral 2)) "+
			"(list (intLiteral 3))))")
}

func TestParseNegate(t *testing.T) {
	checkExpr(t, "~x", "(negate (id x))")
	// Negation binds tighter than any infix operator, so it takes
	// the operand and not the chain. Multiplication cannot tell the
	// two apart, so "div" is the case that pins it.
	checkExpr(t, "~x * 2",
		"(times (negate (id x)) (intLiteral 2))")
	checkExpr(t, "~x div 2",
		"(div (negate (id x)) (intLiteral 2))")
	checkExpr(t, "~a * ~b",
		"(times (negate (id a)) (negate (id b)))")
	checkExpr(t, "~~x", "(negate (negate (id x)))")
	checkExpr(t, "~a + b", "(plus (negate (id a)) (id b))")
	checkExpr(t, "1 + ~a", "(plus (intLiteral 1) (negate (id a)))")
	// Negation is looser than application, as in morel-java, so
	// "~f x" negates the result of "f x".
	checkExpr(t, "~f x", "(negate (apply (id f) (id x)))")
	checkExpr(t, "~(1 + 2)",
		"(negate (plus (intLiteral 1) (intLiteral 2)))")
	checkExpr(t, "~ 1", "(negate (intLiteral 1))")
}

func TestParseIf(t *testing.T) {
	checkExpr(t, "if a then b else c",
		"(if (id a) (id b) (id c))")
	// A conditional can be an operand.
	checkExpr(t, "2 * if a then b else c",
		"(times (intLiteral 2) (if (id a) (id b) (id c)))")
	checkExpr(t, "1 + case x of _ => 2",
		"(plus (intLiteral 1) (case (id x) (match (wildcardPat) "+
			"(intLiteral 2))))")
}

func TestParseFn(t *testing.T) {
	checkExpr(t, "fn x => x", "(fn (match (idPat x) (id x)))")
	checkExpr(t, "fn _ => 1",
		"(fn (match (wildcardPat) (intLiteral 1)))")
	checkExpr(t, "fn 0 => 1 | x => x",
		"(fn (match (intLiteralPat 0) (intLiteral 1)) (match "+
			"(idPat x) (id x)))")
	// The body extends as far right as possible.
	checkExpr(t, "fn x => x + 1",
		"(fn (match (idPat x) (plus (id x) (intLiteral 1))))")
}

func TestParseCase(t *testing.T) {
	checkExpr(t, "case x of 0 => 1 | _ => 2",
		"(case (id x) (match (intLiteralPat 0) (intLiteral 1)) "+
			"(match (wildcardPat) (intLiteral 2)))")
}

func TestParsePatterns(t *testing.T) {
	checkExpr(t, "fn (a, b) => a",
		"(fn (match (tuplePat (idPat a) (idPat b)) (id a)))")
	// The unit pattern is an empty tuple pattern.
	checkExpr(t, "fn () => 1",
		"(fn (match (tuplePat) (intLiteral 1)))")
	checkExpr(t, "fn x :: xs => x",
		"(fn (match (consPat (idPat x) (idPat xs)) (id x)))")
	checkExpr(t, "fn [a, b] => a",
		"(fn (match (listPat (idPat a) (idPat b)) (id a)))")
	checkExpr(t, "fn {a, b} => a",
		"(fn (match (recordPat (a (idPat a)) (b (idPat b))) "+
			"(id a)))")
	checkExpr(t, "fn {a = p} => p",
		"(fn (match (recordPat (a (idPat p))) (id p)))")
	checkExpr(t, "fn {a, ...} => a",
		"(fn (match (recordPat (a (idPat a)) ...) (id a)))")
	checkExpr(t, "fn all as (a, b) => a",
		"(fn (match (asPat (idPat all) (tuplePat (idPat a) "+
			"(idPat b))) (id a)))")
	checkExpr(t, "fn (a :: b) :: c => 1",
		"(fn (match (consPat (consPat (idPat a) (idPat b)) "+
			"(idPat c)) (intLiteral 1)))")
}

func checkDecl(t *testing.T, src, want string) {
	t.Helper()
	n, err := parse.DeclOrExpr("stdIn", src)
	if err != nil {
		t.Fatalf("DeclOrExpr(%q): %v", src, err)
	}
	if got := parse.Dump(n); got != want {
		t.Errorf("DeclOrExpr(%q):\n got %s\nwant %s",
			src, got, want)
	}
}

func TestParseValDecl(t *testing.T) {
	checkDecl(t, "val x = 1",
		"(valDecl (valBind (idPat x) (intLiteral 1)))")
	checkDecl(t, "val rec f = fn x => x",
		"(valDecl (valBind (idPat f) (fn (match (idPat x) "+
			"(id x)))))")
	checkDecl(t, "val x = 1 and y = 2",
		"(valDecl (valBind (idPat x) (intLiteral 1)) (valBind "+
			"(idPat y) (intLiteral 2)))")
	checkDecl(t, "val (a, b) = p",
		"(valDecl (valBind (tuplePat (idPat a) (idPat b)) "+
			"(id p)))")
	// The first "=" binds; later ones are operators.
	checkDecl(t, "val b = 1 = 2",
		"(valDecl (valBind (idPat b) (eq (intLiteral 1) "+
			"(intLiteral 2))))")
}

func TestParseFunDecl(t *testing.T) {
	checkDecl(t, "fun f x = x",
		"(funDecl (funBind (funMatch f (idPat x) (id x))))")
	checkDecl(t, "fun f 0 = 1 | f x = x + 1",
		"(funDecl (funBind (funMatch f (intLiteralPat 0) "+
			"(intLiteral 1)) (funMatch f (idPat x) (plus (id x) "+
			"(intLiteral 1)))))")
	checkDecl(t, "fun f x y = x",
		"(funDecl (funBind (funMatch f (idPat x) (idPat y) "+
			"(id x))))")
	checkDecl(t, "fun add (a, b) = a + b",
		"(funDecl (funBind (funMatch add (tuplePat (idPat a) "+
			"(idPat b)) (plus (id a) (id b)))))")
	checkDecl(t, "fun f x = x and g y = y",
		"(funDecl (funBind (funMatch f (idPat x) (id x))) "+
			"(funBind (funMatch g (idPat y) (id y))))")
}

func TestParseLet(t *testing.T) {
	checkExpr(t, "let val x = 1 in x end",
		"(let (valDecl (valBind (idPat x) (intLiteral 1))) "+
			"(id x))")
	// Declarations may be separated by ";" or nothing.
	checkExpr(t, "let val x = 1; val y = 2 in x + y end",
		"(let (valDecl (valBind (idPat x) (intLiteral 1))) "+
			"(valDecl (valBind (idPat y) (intLiteral 2))) (plus "+
			"(id x) (id y)))")
	checkExpr(t, "let val x = 1 val y = 2 in x end",
		"(let (valDecl (valBind (idPat x) (intLiteral 1))) "+
			"(valDecl (valBind (idPat y) (intLiteral 2))) (id x))")
	checkExpr(t, "let fun f x = x in f 1 end",
		"(let (funDecl (funBind (funMatch f (idPat x) (id x)))) "+
			"(apply (id f) (intLiteral 1)))")
}

func TestStmt(t *testing.T) {
	e, err := parse.Stmt("stdIn", "f 1;")
	if err != nil {
		t.Fatal(err)
	}
	if got := parse.Dump(e); got != "(apply (id f) (intLiteral 1))" {
		t.Errorf("got %s", got)
	}
	_, err = parse.Stmt("stdIn", "f 1")
	if err == nil {
		t.Fatal("expected error")
	}
	_, err = parse.Stmt("stdIn", "f 1; 2")
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestUnquote(t *testing.T) {
	for text, want := range map[string]string{
		`"ab"`:      "ab",
		`""`:        "",
		`"a\nb"`:    "a\nb",
		`"q\"q\\q"`: `q"q\q`,
		`"\097"`:    "a",
		`"\^A"`:     "\x01",
		`#"a"`:      "a",
		`#"\t"`:     "\t",
	} {
		if got := parse.Unquote(text); got != want {
			t.Errorf("Unquote(%q) = %q, want %q",
				text, got, want)
		}
	}
}

func TestParseTypeAnnotations(t *testing.T) {
	checkExpr(t, "1 : int",
		"(annotatedExp (intLiteral 1) (namedType int))")
	// ":" binds loosest.
	checkExpr(t, "1 + 2 : int",
		"(annotatedExp (plus (intLiteral 1) (intLiteral 2)) "+
			"(namedType int))")
	checkExpr(t, "x : int list",
		"(annotatedExp (id x) (namedType list (namedType int)))")
	checkExpr(t, "x : int list list",
		"(annotatedExp (id x) (namedType list (namedType list "+
			"(namedType int))))")
	checkExpr(t, "f : int -> int -> int",
		"(annotatedExp (id f) (functionType (namedType int) "+
			"(functionType (namedType int) (namedType int))))")
	checkExpr(t, "x : int * bool * int",
		"(annotatedExp (id x) (tupleType (namedType int) "+
			"(namedType bool) (namedType int)))")
	checkExpr(t, "x : {a: int, b: string}",
		"(annotatedExp (id x) (recordType (a (namedType int)) "+
			"(b (namedType string))))")
	checkExpr(t, "x : 'a",
		"(annotatedExp (id x) (tyVar 'a))")
	checkExpr(t, "x : ('a, 'b) pair",
		"(annotatedExp (id x) (namedType pair (tyVar 'a) "+
			"(tyVar 'b)))")
	checkExpr(t, "x : (int -> int) list",
		"(annotatedExp (id x) (namedType list (functionType "+
			"(namedType int) (namedType int))))")
	checkExpr(t, "x : unit",
		"(annotatedExp (id x) (namedType unit))")
}

func TestParseAnnotatedPatterns(t *testing.T) {
	checkExpr(t, "fn (x : int) => x",
		"(fn (match (annotatedPat (idPat x) (namedType int)) "+
			"(id x)))")
	checkDecl(t, "val x : int = 1",
		"(valDecl (valBind (annotatedPat (idPat x) "+
			"(namedType int)) (intLiteral 1)))")
	checkDecl(t, "fun f (x : int) : int = x",
		"(funDecl (funBind (funMatch f (annotatedPat (idPat x) "+
			"(namedType int)) (namedType int) (id x))))")
}

func TestParseDatatypeDecl(t *testing.T) {
	checkDecl(t, "datatype color = RED | GREEN",
		"(datatypeDecl (datatypeBind (id color) (tyCon "+
			"(id RED)) (tyCon (id GREEN))))")
	checkDecl(t, "datatype tree = LEAF of int | NODE of tree * tree",
		"(datatypeDecl (datatypeBind (id tree) (tyCon (id LEAF) "+
			"(namedType int)) (tyCon (id NODE) (tupleType "+
			"(namedType tree) (namedType tree)))))")
	checkDecl(t, "datatype 'a opt = N | S of 'a",
		"(datatypeDecl (datatypeBind (tyVar 'a) (id opt) (tyCon "+
			"(id N)) (tyCon (id S) (tyVar 'a))))")
	checkDecl(t, "datatype ('a, 'b) pair = P of 'a * 'b",
		"(datatypeDecl (datatypeBind (tyVar 'a) (tyVar 'b) "+
			"(id pair) (tyCon (id P) (tupleType (tyVar 'a) "+
			"(tyVar 'b)))))")
	checkDecl(t, "datatype d = A | B and e = C",
		"(datatypeDecl (datatypeBind (id d) (tyCon (id A)) "+
			"(tyCon (id B))) (datatypeBind (id e) (tyCon (id C))))")
}

func TestParseTypeDecl(t *testing.T) {
	checkDecl(t, "type point = int * int",
		"(typeDecl (typeBind (id point) (tupleType "+
			"(namedType int) (namedType int))))")
}

func TestParseFrom(t *testing.T) {
	checkExpr(t, "from x in [1, 2]",
		"(from (scan (idPat x) (list (intLiteral 1) "+
			"(intLiteral 2))))")
	checkExpr(t, "from x in [1, 2] yield x + 1",
		"(from (scan (idPat x) (list (intLiteral 1) "+
			"(intLiteral 2))) (yield (plus (id x) (intLiteral 1))))")
	checkExpr(t, "from x in xs where x > 1",
		"(from (scan (idPat x) (id xs)) (where (gt (id x) "+
			"(intLiteral 1))))")
	checkExpr(t, "from x in xs, y in ys",
		"(from (scan (idPat x) (id xs)) (scan (idPat y) (id ys)))")
	checkExpr(t, "from x = 1",
		"(from (scan (idPat x) (fromEq (intLiteral 1))))")
	checkExpr(t, "from x", "(from (scan (idPat x)))")
	checkExpr(t, "from (a, b) in ps",
		"(from (scan (tuplePat (idPat a) (idPat b)) (id ps)))")
	// A join unparses as a comma scan.
	checkExpr(t, "from x in xs join y in ys on x = y",
		"(from (scan (idPat x) (id xs)) (scan (idPat y) (id ys) "+
			"(eq (id x) (id y))))")
	checkExpr(t, "from x in xs where x > 1 yield x * 2",
		"(from (scan (idPat x) (id xs)) (where (gt (id x) "+
			"(intLiteral 1))) (yield (times (id x) (intLiteral 2))))")
	// An implicit record field unparses bare.
	checkExpr(t, "from x in xs yield {x, y = x + 1}",
		"(from (scan (idPat x) (id xs)) (yield (record (x "+
			"(id x)) (y (plus (id x) (intLiteral 1))))))")
	// A field selection unparses in selector form.
	checkExpr(t, "from e in emps yield e.name",
		"(from (scan (idPat e) (id emps)) (yield (apply "+
			"(recordSelector name) (id e))))")
}

func TestParseQuerySteps(t *testing.T) {
	checkExpr(t, "from x in xs group x mod 2",
		"(from (scan (idPat x) (id xs)) (group (mod (id x) "+
			"(intLiteral 2))))")
	checkExpr(t, "from x in xs group {}",
		"(from (scan (idPat x) (id xs)) (group (record)))")
	checkExpr(t,
		"from x in xs group {a = x} compute {c = count over ()}",
		"(from (scan (idPat x) (id xs)) (group (record (a "+
			"(id x))) (record (c (aggregate (id count) "+
			"(unitLiteral))))))")
	checkExpr(t,
		"from x in xs group g = {a = x} compute {c = count over ()}",
		"(from (scan (idPat x) (id xs)) (group (id g) (record "+
			"(a (id x))) (record (c (aggregate (id count) "+
			"(unitLiteral))))))")
	checkExpr(t, "from k in ks order DESC k",
		"(from (scan (idPat k) (id ks)) (order (apply (id DESC) "+
			"(id k))))")
	checkExpr(t, "from k in ks order k",
		"(from (scan (idPat k) (id ks)) (order (id k)))")
	checkExpr(t, "from i in xs distinct",
		"(from (scan (idPat i) (id xs)) (distinct))")
	checkExpr(t, "from x in xs unorder",
		"(from (scan (idPat x) (id xs)) (unorder))")
	checkExpr(t, "from i in xs union ys",
		"(from (scan (idPat i) (id xs)) (union (id ys)))")
	checkExpr(t, "from i in xs intersect ys except zs",
		"(from (scan (idPat i) (id xs)) (intersect (id ys)) "+
			"(except (id zs)))")
	checkExpr(t, "from i in xs union distinct ys",
		"(from (scan (idPat i) (id xs)) (union distinct (id ys)))")
	checkExpr(t, "from i in xs skip 2 take 3",
		"(from (scan (idPat i) (id xs)) (skip (intLiteral 2)) "+
			"(take (intLiteral 3)))")
	checkExpr(t, "from i in xs into f",
		"(from (scan (idPat i) (id xs)) (into (id f)))")
	checkExpr(t, "from i in xs through p in f",
		"(from (scan (idPat i) (id xs)) (through (idPat p) "+
			"(id f)))")
	checkExpr(t, "from x in xs yield ordinal",
		"(from (scan (idPat x) (id xs)) (yield (ordinal)))")
	checkExpr(t, "from x in xs yield current + 1",
		"(from (scan (idPat x) (id xs)) (yield (plus (current) "+
			"(intLiteral 1))))")
}

func TestParseQuantifiers(t *testing.T) {
	checkExpr(t, "exists e in emps where e > 1",
		"(exists (scan (idPat e) (id emps)) (where (gt (id e) "+
			"(intLiteral 1))))")
	checkExpr(t, "forall e in emps require e > 1",
		"(forall (scan (idPat e) (id emps)) (require (gt (id e) "+
			"(intLiteral 1))))")
}

func TestParseConstructorPatterns(t *testing.T) {
	checkExpr(t, "fn SOME x => x | NONE => 0",
		"(fn (match (conPat (id SOME) (idPat x)) (id x)) (match "+
			"(idPat NONE) (intLiteral 0)))")
	checkExpr(t, "fn (x, SOME y) => y",
		"(fn (match (tuplePat (idPat x) (conPat (id SOME) "+
			"(idPat y))) (id y)))")
	// In a fun clause, a bare constructor stays a name pattern;
	// application happens only inside full patterns.
	checkDecl(t, "fun height Empty = 0 | height (Node (l, r)) = 1",
		"(funDecl (funBind (funMatch height (idPat Empty) "+
			"(intLiteral 0)) (funMatch height (conPat (id Node) "+
			"(tuplePat (idPat l) (idPat r))) (intLiteral 1))))")
}

func TestParseHardening(t *testing.T) {
	checkExpr(t, "t.1", "(apply (recordSelector 1) (id t))")
	checkExpr(t, "{1 = true, 2 = 0}",
		"(record (1 (id true)) (2 (intLiteral 0)))")
	checkExpr(t, "`o`", "(id `o`)")
	checkDecl(t, "fun `<<` (a, b) = a",
		"(funDecl (funBind (funMatch << (tuplePat (idPat a) "+
			"(idPat b)) (id a))))")
	checkExpr(t, "from x in xs group {} compute elements",
		"(from (scan (idPat x) (id xs)) (group (record) "+
			"(elements)))")
	checkExpr(t, "(from)", "(from)")
	checkExpr(t, "not exists",
		"(apply (id not) (exists))")
	checkExpr(t, "{e replace deptno = 10}",
		"(record (id e) (assignModifier replace (deptno "+
			"(intLiteral 10))))")
	checkExpr(t, "x : typeof y",
		"(annotatedExp (id x) (expressionType (id y)))")
	// A fn is a valid application argument.
	checkExpr(t, "iterate edges fn (a, b) => a",
		"(apply (apply (id iterate) (id edges)) (fn (match "+
			"(tuplePat (idPat a) (idPat b)) (id a))))")
	// A set-op step takes a list of arguments.
	checkExpr(t, "from i in xs except distinct ys, zs",
		"(from (scan (idPat i) (id xs)) (except distinct "+
			"(id ys) (id zs)))")
}
