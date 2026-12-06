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

package eval

import (
	"errors"
	"sync"

	"github.com/hydromatic/morel-go/internal/token"
)

// Con is a datatype constructor value, e.g. "SOME 4". Equality
// and comparison use (Datatype, Ordinal); Name is for printing.
// Arg is nil for a constant constructor such as "NONE".
type Con struct {
	Arg      Val
	Datatype string
	Name     string
	Ordinal  int
}

// Names of the built-in exceptions that the runtime raises.
const (
	ExnBind       = "Bind"
	ExnChr        = "Chr"
	ExnConstraint = "Constraint"
	ExnDate       = "Date"
	ExnDiv        = "Div"
	ExnDomain     = "Domain"
	ExnEmpty      = "Empty"
	ExnFail       = "Fail"
	ExnMatch      = "Match"
	ExnOverflow   = "Overflow"
	ExnSize       = "Size"
	ExnSubscript  = "Subscript"
	ExnTime       = "Time"
	ExnUnequal    = "UnequalLengths"
)

// Relation is a foreign relation: a collection whose rows come
// from outside the session (the scott and foodmart datasets). It
// behaves as its rows everywhere, but prints opaquely as
// "<relation>".
type Relation struct {
	src *relationSource
}

// relationSource holds a relation's rows, which are read the first
// time they are needed, and then kept.
type relationSource struct {
	once sync.Once
	load func() []Val
	rows []Val
}

// NewRelation returns a relation whose rows are already known.
func NewRelation(rows []Val) Relation {
	src := &relationSource{rows: rows}
	src.once.Do(func() {})
	return Relation{src: src}
}

// NewLazyRelation returns a relation whose rows are read by `load`,
// once, when they are first needed. Printing the relation does not
// read them.
func NewLazyRelation(load func() []Val) Relation {
	return Relation{src: &relationSource{load: load}}
}

// Rows returns the relation's rows, reading them if this is the first
// time they are needed.
func (r Relation) Rows() []Val {
	r.src.once.Do(func() { r.src.rows = r.src.load() })
	return r.src.rows
}

// MorelError is a Morel runtime error: the name of the exception
// (e.g. "Div") and the source position it was raised at.
type MorelError struct {
	Span token.Span
	Exn  string
	// ExnValue is the exn value a "raise" expression threw (nil
	// when a built-in raised directly); a payload it carries
	// appears in the report's brackets, e.g.
	// "uncaught exception Fail [Fail: boom]".
	ExnValue Val
	// Desc is the bracketed description of an exception whose
	// message is made when it is raised rather than fixed by its
	// name, as a failed check's is.
	Desc string
	// NoPos is whether the error has no position, and is not to be
	// given the position of the code that it surfaces through: an
	// error that reading a file raises, which morel-java reports at
	// "0.0-0.0".
	NoPos bool
}

func (e *MorelError) Error() string {
	return "uncaught exception " + e.Exn
}

// exnDescriptions are the bracketed descriptions that some
// built-in exceptions carry in their reports.
var exnDescriptions = map[string]string{
	ExnBind:     "nonexhaustive binding failure",
	ExnDiv:      "divide by zero",
	"Domain":    "domain error",
	ExnMatch:    "nonexhaustive match failure",
	ExnOverflow: "overflow",
	ExnSize:     "size",
	"Subscript": "subscript out of bounds",
}

// zeroPos is the position of an exception that has none: the
// shell writes it out rather than leaving the line off.
const zeroPos = "0.0-0.0"

// Summary is how an exception reads when quoted inside another
// message: its name, and its bracketed description if it has one,
// but not where it was raised.
func (e *MorelError) Summary() string {
	s := e.Exn
	if e.Desc != "" {
		return s + " [" + e.Desc + "]"
	}
	if d, ok := exnDescriptions[e.Exn]; ok {
		return s + " [" + d + "]"
	}
	if con, ok := e.ExnValue.(Con); ok && con.Arg != nil {
		return s + " [" + exnMessage(con) + "]"
	}
	return s
}

// Describe renders the exception as the shell reports it:
//
//	uncaught exception Bind [nonexhaustive binding failure]
//	  raised at: stdIn:1.5-1.20
func (e *MorelError) Describe() string {
	s := "uncaught exception " + e.Exn
	if e.Desc != "" {
		s += " [" + e.Desc + "]"
	} else if d, ok := exnDescriptions[e.Exn]; ok {
		s += " [" + d + "]"
	} else if con, ok := e.ExnValue.(Con); ok && con.Arg != nil {
		s += " [" + exnMessage(con) + "]"
	}
	if e.Span != (token.Span{}) {
		s += "\n  raised at: stdIn:" + e.Span.String()
	} else {
		// An exception that nothing gave a position to -- one
		// raised while a range is expanded, say, where no
		// expression is being evaluated -- still says where it
		// came from, naming a position of zeros as morel-java
		// does.
		s += "\n  raised at: " + zeroPos
	}
	return s
}

// stampSpan gives a Morel error that has no position yet the
// given one; the innermost location that knows where it is wins.
func stampSpan(err error, span token.Span) error {
	var morelErr *MorelError
	if errors.As(err, &morelErr) && !morelErr.NoPos &&
		morelErr.Span == (token.Span{}) {
		morelErr.Span = span
	}
	return err
}

// restampSpan replaces a Morel error's position with the given one.
// An error surfacing from an application's function subexpression is
// a curried built-in rejecting a partial argument (such as Real.fmt
// on an invalid precision); it is reported at the whole
// application, not at the partial.
func restampSpan(err error, span token.Span) error {
	var morelErr *MorelError
	if errors.As(err, &morelErr) && !morelErr.NoPos {
		morelErr.Span = span
	}
	return err
}
