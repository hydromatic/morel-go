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

package shell

import (
	"fmt"
	"math/big"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hydromatic/morel-go/internal/compile"
	"github.com/hydromatic/morel-go/internal/core"
	"github.com/hydromatic/morel-go/internal/eval"
	"github.com/hydromatic/morel-go/internal/parse"
	"github.com/hydromatic/morel-go/internal/types"
)

// The Sys structure. Its implementations live on the kernel,
// because they read and write session state; NewKernel injects
// them alongside the pure built-ins.

// The product name and version.
const (
	productName    = "morel-go"
	productVersion = "0.8.0"
)

// Banner is the shell's startup banner, for a front end that
// prints it before the first prompt.
func Banner() string { return bannerText() }

// bannerText is the shell's banner. Go version numbers start with
// 'v', which the banner supplies; productVersion does not carry it.
func bannerText() string {
	return productName + " v" + productVersion +
		" (" + runtime.Version() + ", " +
		runtime.GOOS + "/" + runtime.GOARCH + ")"
}

// propKind says what values a property accepts.
type propKind int

const (
	intProp propKind = iota
	boolProp
	stringProp
	// outputProp accepts an output-mode name, shown uppercase
	// ("CLASSIC", "TABULAR").
	outputProp
	// bigIntProp accepts a number too large for a Morel "int",
	// written as an int or as a numeral in a string.
	bigIntProp
	// fileProp accepts a file name, written as a string.
	fileProp
	// dynamicProp is computed from the session (banner,
	// productName) and cannot be set.
	dynamicProp
)

// propType is a property's Morel type: how the type is written,
// whether it admits NONE, and what it checks of a value.
//
// The type is written as Morel writes it, conditions included --
// "(int check i => i >= 0) option" -- so that a condition is
// stated once, in the type, however many properties share it.
type propType struct {
	// name is the type as Morel writes it, conditions included.
	name string
	// option is whether the type admits NONE.
	option bool
	// checkInt is the condition an int value must satisfy, or nil
	// if the type checks nothing. NONE is never offered to it.
	checkInt func(int) bool
	// checkBig is the same for an "IntInf.int" value.
	checkBig func(*big.Int) bool
}

// The property types. A type that checks a condition names it in
// the type, so a rejected value is answered with the condition it
// failed.
var (
	tBool      = propType{name: "bool"}
	tEnum      = propType{name: "enum"}
	tFile      = propType{name: "file"}
	tInt       = propType{name: "int"}
	tString    = propType{name: "string"}
	tStringOpt = propType{name: "string option", option: true}
	// tNonNegIntOpt is the type of the printing properties
	// that count characters or elements: NONE is "no limit", and
	// a count, if given, must not be negative.
	tNonNegIntOpt = propType{
		name:     "(int check i => i >= 0) option",
		option:   true,
		checkInt: func(i int) bool { return i >= 0 },
	}
	// tPosIntOpt is the type of a printing property for which
	// zero would mean nothing: NONE turns it off instead.
	tPosIntOpt = propType{
		name:     "(int check i => i > 0) option",
		option:   true,
		checkInt: func(i int) bool { return i > 0 },
	}
	// tPosIntInf is a count that may exceed an "int", and must
	// be positive.
	tPosIntInf = propType{
		name:     "IntInf.int check i => i > 0",
		checkBig: func(n *big.Int) bool { return n.Sign() > 0 },
	}
)

// sysProp describes a session property: its kind, its Morel type,
// and its default rendering (nil means the property has no value
// of its own and showProp computes one).
type sysProp struct {
	dflt *string
	kind propKind
	typ  propType
}

func text(s string) *string { return &s }

// Names of the integer printing properties.
const (
	lineWidthProp   = "lineWidth"
	printDepthProp  = "printDepth"
	printLengthProp = "printLength"
	rawStringsProp  = "rawStrings"
	stringDepthProp = "stringDepth"
	stringFoldProp  = "stringFold"
)

// maxUseDepthProp is how deeply "use" may nest, and its default. A
// script that nests more deeply than that is almost certainly
// recursing, directly or indirectly, into a file it is already
// reading. NONE means no limit.
const (
	maxUseDepthProp    = "maxUseDepth"
	maxUseDepthDefault = 50
)

// rangeMaxLengthProp is the largest number of values that
// expanding a range may produce, and its default, 2^24 - 1, the
// same as "Vector.maxLen". It is larger than a Morel "int" can
// hold in general, so it is kept as a numeral.
const (
	rangeMaxLengthProp    = "rangeMaxLength"
	rangeMaxLengthDefault = "16777215"
)

// sysProps is the property table: every property is
// accepted, shown, and unset; the printing properties (and
// later "output") change behavior.
var sysProps = map[string]sysProp{
	// lint: sort until '^}' where '^\t"'
	"banner":               {nil, dynamicProp, tString},
	"colorScheme":          {nil, stringProp, tStringOpt},
	"directory":            {nil, fileProp, tFile},
	"excludeStructures":    {text("^Test$"), stringProp, tString},
	"hybrid":               {text("false"), boolProp, tBool},
	"inlinePassCount":      {text("5"), intProp, tInt},
	lineWidthProp:          {nil, intProp, tNonNegIntOpt},
	"matchCoverageEnabled": {text("true"), boolProp, tBool},
	"matchStrict":          {text("false"), boolProp, tBool},
	maxUseDepthProp:        {nil, intProp, tNonNegIntOpt},
	"now":                  {nil, stringProp, tStringOpt},
	"output":               {text("CLASSIC"), outputProp, tEnum},
	printDepthProp:         {nil, intProp, tNonNegIntOpt},
	printLengthProp:        {nil, intProp, tNonNegIntOpt},
	"productName":          {nil, dynamicProp, tString},
	"productVersion":       {nil, dynamicProp, tString},
	rangeMaxLengthProp: {
		text(rangeMaxLengthDefault), bigIntProp, tPosIntInf,
	},
	rawStringsProp:       {nil, intProp, tNonNegIntOpt},
	"relationalize":      {text("false"), boolProp, tBool},
	"scriptDirectory":    {nil, fileProp, tFile},
	"sparkFallback":      {text("true"), boolProp, tBool},
	"sparkPushDown":      {text("false"), boolProp, tBool},
	stringDepthProp:      {nil, intProp, tNonNegIntOpt},
	stringFoldProp:       {nil, intProp, tPosIntOpt},
	"terminalBackground": {nil, stringProp, tStringOpt},
	"timeZone":           {nil, stringProp, tStringOpt},
}

// upperNames maps each property's UPPER_CASE name to its
// camelCase name; for example, "PRINT_LENGTH" to "printLength".
// A property answers to either.
var upperNames = func() map[string]string {
	m := make(map[string]string, len(sysProps))
	for name := range sysProps {
		m[upperName(name)] = name
	}
	return m
}()

// upperName converts a property's camelCase name to its
// UPPER_CASE name; for example, "printLength" to "PRINT_LENGTH".
func upperName(camelName string) string {
	var b strings.Builder
	for _, c := range camelName {
		if unicode.IsUpper(c) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToUpper(c))
	}
	return b.String()
}

// bigIntValue reads a property value written as a Morel "int" or
// as a numeral in a string, the latter for a number that an "int"
// cannot hold.
func bigIntValue(v eval.Val) (*big.Int, bool) {
	switch n := v.(type) {
	case int32:
		return big.NewInt(int64(n)), true
	case string:
		const decimal = 10
		i, ok := new(big.Int).SetString(n, decimal)
		return i, ok
	}
	return nil, false
}

// intPropField returns the config field backing an integer
// printing property, or nil for the others.
func (c *Config) intPropField(name string) *int {
	// lint: sort until '^	}' where '^	case '
	switch name {
	case lineWidthProp:
		return &c.LineWidth
	case maxUseDepthProp:
		return &c.MaxUseDepth
	case printDepthProp:
		return &c.PrintDepth
	case printLengthProp:
		return &c.PrintLength
	case rawStringsProp:
		return &c.RawStrings
	case stringDepthProp:
		return &c.StringDepth
	case stringFoldProp:
		return &c.StringFold
	default:
		return nil
	}
}

// intPropDefault returns an integer printing property's
// default.
func intPropDefault(name string) int {
	// lint: sort until '^	}' where '^	case '
	switch name {
	case lineWidthProp:
		return defaultLineWidth
	case maxUseDepthProp:
		return maxUseDepthDefault
	case printDepthProp:
		return defaultPrintDepth
	case printLengthProp:
		return defaultPrintLength
	case rawStringsProp:
		return defaultRawStrings
	case stringDepthProp:
		return defaultStringDepth
	default:
		return 0
	}
}

// sysBuiltins returns the Sys implementations, and their
// top-level aliases, for NewKernel to inject.
func (k *Kernel) sysBuiltins() map[string]eval.Val {
	m := map[string]eval.Val{
		"Sys.clearEnv":          eval.Fn(k.sysClearEnv),
		"Sys.colorSchemes":      eval.Fn(k.sysColorSchemes),
		"Sys.deduceColorScheme": eval.Fn(k.sysDeduceColorScheme),
		"Sys.env":               eval.Fn(k.sysEnv),
		"Sys.plan":              eval.Fn(k.sysPlan),
		"Sys.planEx":            eval.Fn(k.sysPlanEx),
		"Sys.planOf":            eval.Fn(k.sysPlanOf),
		"Sys.set":               eval.Fn(k.sysSet),
		"Sys.show":              eval.Fn(k.sysShow),
		"Sys.showAll":           eval.Fn(k.sysShowAll),
		"Sys.unset":             eval.Fn(k.sysUnset),
		"Variant.print": eval.Fn(func(arg eval.Val) (eval.Val, error) {
			return compile.VariantPrint(arg, k.sys), nil
		}),
		"Variant.parse": eval.Fn(func(arg eval.Val) (eval.Val, error) {
			s, _ := arg.(string)
			return compile.VariantParse(s, k.sys)
		}),
		// "Test.bagSum" and "Test.listSum" are "sum" with a narrower
		// type; the compiler replaces each with "sum" for its
		// element type, as it does "Relational.sum".
		"Test.bagSum": eval.SumFn(int32(0)),
		"Test.foo": eval.Fn(func(arg eval.Val) (eval.Val, error) {
			i, _ := arg.(int32)
			return i + 1, nil
		}),
		"Test.highlight": eval.Fn(func(arg eval.Val) (eval.Val, error) {
			s, _ := arg.(string)
			return Highlight(s), nil
		}),
		"Test.listSum": eval.SumFn(int32(0)),
		"Test.tick": eval.Fn(func(arg eval.Val) (eval.Val, error) {
			if k.ticks == nil {
				return nil, failf("call Test.zeroTicks first")
			}
			*k.ticks++
			return arg, nil
		}),
		"Test.ticks": eval.Fn(func(eval.Val) (eval.Val, error) {
			if k.ticks == nil {
				return nil, failf("call Test.zeroTicks first")
			}
			return *k.ticks, nil
		}),
		"Test.zeroTicks": eval.Fn(func(eval.Val) (eval.Val, error) {
			k.ticks = new(int32)
			return core.Unit{}, nil
		}),
		"Time.now": eval.Fn(k.timeNow),
		"Date.date": eval.Fn(func(arg eval.Val) (eval.Val, error) {
			rec, _ := arg.([]eval.Val)
			return eval.DateConstructRecord(rec, k.timeZone())
		}),
		"Date.fromTimeLocal": eval.Fn(func(arg eval.Val) (eval.Val, error) {
			return eval.DateFromTimeLocal(arg, k.timeZone()), nil
		}),
		"Date.localOffset": eval.Fn(func(eval.Val) (eval.Val, error) {
			return eval.DateLocalOffset(k.timeZone(), k.nowTime()), nil
		}),
	}
	// morel-go has no Spark adapter. The "Spark" structure exists
	// so that a script sees the same environment as in morel-java,
	// but each of its functions fails.
	for _, name := range []string{
		"catalog", "close", "connect", "connectDefault", "execute",
		"prepare", "remote", "toString", "using",
	} {
		m["Spark."+name] = eval.Fn(func(eval.Val) (eval.Val, error) {
			return nil, failf("Spark.%s: morel-go has no Spark adapter",
				name)
		})
	}
	m["clearEnv"] = m["Sys.clearEnv"]
	m["env"] = m["Sys.env"]
	m["plan"] = m["Sys.plan"]
	m["planEx"] = m["Sys.planEx"]
	m["planOf"] = m["Sys.planOf"]
	m["set"] = m["Sys.set"]
	m["show"] = m["Sys.show"]
	m["showAll"] = m["Sys.showAll"]
	m["unset"] = m["Sys.unset"]
	return m
}

// sysPlanOf is "Sys.planOf e" used as a value rather than
// applied.
//
// The resolver replaces an application of it with the plan of its
// argument, which is not evaluated, so this runs only where
// something takes the function itself -- "map Sys.planOf xs", say
// -- and by then the argument is a value and its plan is gone.
func (k *Kernel) sysPlanOf(eval.Val) (eval.Val, error) {
	return "Sys.planOf must be applied to an expression", nil
}

// sysPlanEx is "Sys.planEx phase": the most recent statement's
// declaration re-planned to the numbered pass, rendered as
// source.
func (k *Kernel) sysPlanEx(arg eval.Val) (eval.Val, error) {
	phase, ok := arg.(string)
	if !ok {
		return "Error re-planning: not a phase", nil
	}
	if k.planExDecl == nil {
		return "No previous command to re-plan", nil
	}
	d := compile.Replan(k.planExDecl, k.inlineEnv(), k.sys,
		k.recFns, k.inlinePassCount(), phase)
	// A query's plan is its tree, as morel-java prints it.
	// A phase before inlining, "~1", prints the query as written;
	// any other has been through the inliner.
	inlined := !strings.HasPrefix(phase, "~")
	return compile.RelPlanDecl(k.sys, d, k.config.LineWidth, inlined), nil
}

// sysClearEnv is "Sys.clearEnv ()": it resets the session
// environment to its freshly initialized state — dropping every
// user binding, value, and overload — and returns unit.
func (k *Kernel) sysClearEnv(eval.Val) (eval.Val, error) {
	k.clearEnv()
	return core.Unit{}, nil
}

// sysPlan is "Sys.plan ()": the compiled plan of the most
// recently executed statement, as a string.
func (k *Kernel) sysPlan(eval.Val) (eval.Val, error) {
	if k.lastCode == nil {
		return "", nil
	}
	return k.lastCode.Describe(), nil
}

// timeNow is "Time.now ()": the current time as nanoseconds. It
// reads the "now" property, an ISO-8601 instant, so tests are
// deterministic; absent or unparsable, it uses the wall clock.
func (k *Kernel) timeNow(eval.Val) (eval.Val, error) {
	return k.nowTime().UnixNano(), nil
}

// nowTime is the reference instant: the "now" property parsed as an
// ISO-8601 instant, or the wall clock when absent or unparsable.
func (k *Kernel) nowTime() time.Time {
	t, err := time.Parse(time.RFC3339, k.config.props["now"])
	if err != nil {
		return time.Now()
	}
	return t
}

// timeZone is the session's zone from the "timeZone" property, or
// the local zone when absent or unknown.
func (k *Kernel) timeZone() *time.Location {
	name := k.config.props["timeZone"]
	if name == "" {
		return time.Local //nolint:gosmopolitan // the session default
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.Local //nolint:gosmopolitan // fallback default
	}
	return loc
}

// sysEnv is "Sys.env ()": the environment's bindings as (name,
// type) pairs, sorted by name, with polymorphic types
// forall-quantified.
func (k *Kernel) sysEnv(eval.Val) (eval.Val, error) {
	// A name may be bound more than once -- the basis binds
	// "exnMessage", and so does the General signature -- and the
	// environment says what a name means now, so each is listed
	// once, with the type of the binding in force.
	byName := make(map[string]types.Type, len(k.bindings))
	for _, b := range k.bindings {
		byName[b.Name] = b.Type
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]eval.Val, len(names))
	for i, name := range names {
		out[i] = []eval.Val{
			name,
			k.envTypeString(name, byName[name]),
		}
	}
	return out, nil
}

// envTypeString renders a binding's type as Sys.env shows it:
// "forall 'a 'b. " precedes a polymorphic type.
//
// A nullary datatype constructor is not quantified: NONE is one
// value of the option datatype, not a family of them, so it shows
// as "'a option". "nil" is not one of these -- the empty list is a
// value of the built-in list type, not a constructor of a declared
// datatype -- so it keeps its "forall".
func (k *Kernel) envTypeString(name string, t types.Type) string {
	t = userFacing(k.sys, t)
	if rec, isRecord := t.(*types.Record); isRecord {
		return k.envRecordString(rec, name)
	}
	n := 0
	countTypeVars(t, &n)
	if n == 0 || k.isDatatypeCon(name) {
		return t.String()
	}
	var b strings.Builder
	b.WriteString("forall")
	for i := range n {
		b.WriteString(" " + k.sys.Var(i).String())
	}
	b.WriteString(". " + t.String())
	return b.String()
}

// envRecordString renders a record -- a structure is one, its
// members its fields -- with each member quantified on its own.
// morel-java quantifies inside the record rather than outside it,
// because each member is independently polymorphic: two members
// that both mention "'a" do not thereby share a type.
func (k *Kernel) envRecordString(rec *types.Record, name string,
) string {
	relational := name == "Relational"
	var b strings.Builder
	b.WriteString("{")
	for i, f := range rec.Fields {
		if i > 0 {
			b.WriteString(", ")
		}
		// A member whose name is a keyword is quoted, as it must
		// be written and as the pretty-printer writes it.
		b.WriteString(parse.QuoteIdent(f.Label) + ":")
		if variants := compile.StatVariants(f.Label); relational &&
			variants != nil {
			// An overloaded member lists its variants.
			b.WriteString("multi(" + strings.Join(variants, ",") + ")")
			continue
		}
		if others := k.memberOverloads[name+"."+f.Label]; others != nil {
			// A member declared more than once lists its forms, the
			// structure's field first.
			forms := []string{k.memberTypeString(f.Type)}
			for _, t := range others {
				forms = append(forms, k.memberTypeString(t))
			}
			b.WriteString("multi(" + strings.Join(forms, ",") + ")")
			continue
		}
		b.WriteString(k.memberTypeString(f.Type))
	}
	if rec.Progressive {
		if len(rec.Fields) > 0 {
			b.WriteString(", ")
		}
		b.WriteString("...")
	}
	b.WriteString("}")
	return b.String()
}

// memberTypeString renders one member of a record: its type
// variables renumbered from "'a" -- the record numbers them
// across all its members, so one member alone may start at "'c"
// -- and quantified if it has any.
func (k *Kernel) memberTypeString(t types.Type) string {
	ordinals := varOrdinals(t)
	if len(ordinals) == 0 {
		return t.String()
	}
	args := make([]types.Type, ordinals[len(ordinals)-1]+1)
	for i := range args {
		args[i] = k.sys.Var(i)
	}
	for i, ordinal := range ordinals {
		args[ordinal] = k.sys.Var(i)
	}
	var b strings.Builder
	b.WriteString("forall")
	for i := range ordinals {
		b.WriteString(" " + k.sys.Var(i).String())
	}
	b.WriteString(". " + k.sys.Substitute(t, args).String())
	return b.String()
}

// varOrdinals are the distinct type-variable ordinals in a type,
// in increasing order.
func varOrdinals(t types.Type) []int {
	seen := map[int]bool{}
	forEachVar(t, func(ordinal int) { seen[ordinal] = true })
	ordinals := make([]int, 0, len(seen))
	for ordinal := range seen {
		ordinals = append(ordinals, ordinal)
	}
	slices.Sort(ordinals)
	return ordinals
}

// isDatatypeCon reports whether a name is a nullary constructor
// of a declared datatype, such as NONE or ALL.
func (k *Kernel) isDatatypeCon(name string) bool {
	tc, ok := k.sys.LookupTyCon(name)
	if !ok || tc.Arg != nil {
		return false
	}
	named, ok := tc.Result.(*types.Named)
	if !ok {
		return false
	}
	_, isDatatype := k.sys.DatatypeArity(named.Name)
	return isDatatype
}

// userFacing rewrites a type for display, replacing the internal
// collection type — a list or a bag with its orderedness still
// free, which is what an aggregate such as "count" accepts — with
// a bag, the spelling a user can write. "$collection" is internal
// and its "$" says so; it must not reach the user.
func userFacing(sys *types.System, t types.Type) types.Type {
	// lint: sort until '^	}' where '^	case '
	switch t := t.(type) {
	case *types.Collection:
		return sys.Named(bagType, userFacing(sys, t.Elem))
	case *types.Fn:
		return sys.Fn(userFacing(sys, t.Param),
			userFacing(sys, t.Result))
	case *types.List:
		return sys.List(userFacing(sys, t.Elem))
	case *types.Named:
		args := make([]types.Type, len(t.Args))
		for i, arg := range t.Args {
			args[i] = userFacing(sys, arg)
		}
		return sys.Named(t.Name, args...)
	case *types.Record:
		fields := make([]types.Field, len(t.Fields))
		for i, f := range t.Fields {
			fields[i] = types.Field{
				Label: f.Label, Type: userFacing(sys, f.Type),
			}
		}
		if t.Progressive {
			// A progressive record keeps its "..."; rebuilding it as
			// an ordinary record would drop it, and an empty one
			// would become unit.
			return sys.ProgressiveRecord(fields)
		}
		return sys.Record(fields)
	case *types.Tuple:
		args := make([]types.Type, len(t.Args))
		for i, arg := range t.Args {
			args[i] = userFacing(sys, arg)
		}
		return sys.Tuple(args...)
	default:
		return t
	}
}

// countTypeVars sets n to one more than the highest type-variable
// ordinal in t, so that ordinals 0..n-1 quantify it.
func countTypeVars(t types.Type, n *int) {
	forEachVar(t, func(ordinal int) {
		if ordinal >= *n {
			*n = ordinal + 1
		}
	})
}

// forEachVar calls action for every type variable in t, including
// repeats.
func forEachVar(t types.Type, action func(ordinal int)) {
	// lint: sort until '^	}' where '^	case '
	switch t := t.(type) {
	case *types.Collection:
		forEachVar(t.Elem, action)
	case *types.Fn:
		forEachVar(t.Param, action)
		forEachVar(t.Result, action)
	case *types.List:
		forEachVar(t.Elem, action)
	case *types.Named:
		for _, arg := range t.Args {
			forEachVar(arg, action)
		}
	case *types.Record:
		for _, f := range t.Fields {
			forEachVar(f.Type, action)
		}
	case *types.Tuple:
		for _, arg := range t.Args {
			forEachVar(arg, action)
		}
	case *types.Var:
		action(t.Ordinal)
	}
}

// failf raises Morel's "Fail" exception carrying the given
// message. The evaluator stamps the call's span on it, so the
// report says where the property was being set.
func failf(format string, args ...any) error {
	message := fmt.Sprintf(format, args...)
	return &eval.MorelError{
		Exn:      "Fail",
		ExnValue: eval.Con{Name: "Fail", Arg: message},
	}
}

// unknownProp is the error for a property name that lookupProp
// does not recognize. It names the function that was called, for
// the three are otherwise indistinguishable in the message.
func unknownProp(fnName, name string) error {
	return failf("%s: unknown property '%s'", fnName, name)
}

// wrongType is the error for a value whose type a property will
// not take. It names the property and the Morel type it takes; it
// names neither the value it rejected nor any Go type.
func wrongType(name, typeName string) error {
	return failf("value for property '%s' must have type '%s'",
		name, typeName)
}

// lookupProp finds a property by name.
//
// A property has two names, the camelCase name (for example
// "printLength") and the UPPER_CASE name ("PRINT_LENGTH"); both
// are accepted. The match is case-sensitive, and other spellings
// (for example "printlength") are not recognized.
func lookupProp(name string) (string, sysProp, bool) {
	if prop, ok := sysProps[name]; ok {
		return name, prop, true
	}
	if camelName, ok := upperNames[name]; ok {
		return camelName, sysProps[camelName], true
	}
	return "", sysProp{}, false
}

// unwrapOption reads the argument of "Sys.set" against a
// property's type.
//
// A property of option type takes "SOME v" or "NONE", and takes a
// bare "v" as "SOME v", so that a call written before the property
// became an option still says what it said. A property that is not
// an option takes the value alone, and refuses NONE: there is
// nothing for it to mean.
//
// The second result is false for NONE.
func unwrapOption(t propType, value eval.Val) (eval.Val, bool, bool) {
	con, isCon := value.(eval.Con)
	switch {
	case isCon && con.Name == noneCon:
		return nil, false, t.option
	case isCon && con.Name == someCon:
		return con.Arg, true, t.option
	default:
		return value, true, true
	}
}

// sysSet is "Sys.set (name, value)". An unknown property, or a
// value the property will not take, raises "Fail".
func (k *Kernel) sysSet(arg eval.Val) (eval.Val, error) {
	vals, _ := arg.([]eval.Val)
	rawName, _ := vals[0].(string)
	name, prop, ok := lookupProp(rawName)
	if !ok {
		return nil, unknownProp("set", rawName)
	}
	value, some, okOption := unwrapOption(prop.typ, vals[1])
	if !okOption {
		return nil, wrongType(name, prop.typ.name)
	}
	if !some {
		return k.unsetToNone(name)
	}
	// lint: sort until '^	}' where '^	case '
	switch prop.kind {
	case bigIntProp:
		// The value is an "IntInf.int", so it may be larger than
		// an "int" can hold; such a value is written as a
		// numeral in a string.
		n, isBig := bigIntValue(value)
		if !isBig ||
			prop.typ.checkBig != nil && !prop.typ.checkBig(n) {
			return nil, wrongType(name, prop.typ.name)
		}
		k.config.props[name] = n.String()
		if name == rangeMaxLengthProp {
			eval.SetRangeMaxLength(n)
		}
	case boolProp:
		b, isBool := value.(bool)
		if !isBool {
			return nil, wrongType(name, prop.typ.name)
		}
		k.config.props[name] = strconv.FormatBool(b)
	case dynamicProp:
		return nil, failf("cannot set property '%s'", name)
	case fileProp:
		// A file name is written as a string, but the property's
		// type is "file".
		s, isString := value.(string)
		if !isString {
			return nil, wrongType(name, prop.typ.name)
		}
		k.config.props[name] = s
	case intProp:
		i, isInt := value.(int32)
		if !isInt ||
			prop.typ.checkInt != nil && !prop.typ.checkInt(int(i)) {
			return nil, wrongType(name, prop.typ.name)
		}
		if field := k.config.intPropField(name); field != nil {
			*field = int(i)
		} else {
			k.config.props[name] = strconv.Itoa(int(i))
		}
	case outputProp:
		s, isString := value.(string)
		mode := strings.ToUpper(s)
		if !isString ||
			mode != "CLASSIC" && mode != "TABULAR" {
			return nil, failf(
				"value for property '%s' must be one of: "+
					"'CLASSIC', 'TABULAR'", name)
		}
		k.config.props[name] = mode
	case stringProp:
		s, isString := value.(string)
		if !isString {
			return nil, wrongType(name, prop.typ.name)
		}
		k.config.props[name] = s
	}
	return unitResult()
}

// unsetToNone gives a property of option type the value NONE.
//
// A printing property is held as an int, and a value that its type
// refuses -- a negative width, a zero fold -- is how "no limit" is
// written there, so NONE is stored as one of those. Every other
// property holds its value in the map, where absent is NONE.
func (k *Kernel) unsetToNone(name string) (eval.Val, error) {
	if field := k.config.intPropField(name); field != nil {
		*field = noLimit
	} else {
		delete(k.config.props, name)
	}
	return unitResult()
}

// The names of the "option" constructors, as a value written in
// Morel spells them.
const (
	someCon = "SOME"
	noneCon = "NONE"
)

// noLimit is what a printing property holds for NONE. It is
// refused by both "i >= 0" and "i > 0", so showProp reads it back
// as NONE whichever of the two the property checks.
const noLimit = -1

// sysShow is "Sys.show name": the property's current value as a
// string. A property of option type gives "SOME v" or "NONE", so
// that what is shown is a value that "Sys.set" would accept.
func (k *Kernel) sysShow(arg eval.Val) (eval.Val, error) {
	rawName, _ := arg.(string)
	name, _, ok := lookupProp(rawName)
	if !ok {
		return nil, unknownProp("show", rawName)
	}
	return k.showValue(name), nil
}

// showValue renders a property's value the way "Sys.show" gives
// it: "SOME v" or "NONE" where the property is an option, and the
// value alone where it is not.
func (k *Kernel) showValue(name string) string {
	s, ok := k.showProp(name)
	if !sysProps[name].typ.option {
		return s
	}
	if !ok {
		return noneCon
	}
	return someCon + " " + s
}

// showProp gives a property's current rendering, or false for
// NONE.
func (k *Kernel) showProp(name string) (string, bool) {
	if field := k.config.intPropField(name); field != nil {
		if check := sysProps[name].typ.checkInt; check != nil &&
			!check(*field) {
			return "", false
		}
		return strconv.Itoa(*field), true
	}
	if s, ok := k.config.props[name]; ok {
		return s, true
	}
	// lint: sort until '^	}' where '^	case '
	switch name {
	case "banner":
		return bannerText(), true
	case "directory", "scriptDirectory":
		return k.config.Directory, true
	case "productName":
		return productName, true
	case "productVersion":
		return productVersion, true
	}
	if d := sysProps[name].dflt; d != nil {
		return *d, true
	}
	return "", false
}

// sysColorSchemes is "Sys.colorSchemes ()": the built-in
// syntax-highlighting color schemes, each a record whose "name"
// field is the scheme name and whose remaining fields give the
// style of each token category.
func (k *Kernel) sysColorSchemes(eval.Val) (eval.Val, error) {
	out := make([]eval.Val, len(colorSchemes))
	for i, scheme := range colorSchemes {
		record := make([]eval.Val, len(schemeFields))
		for j, f := range schemeFields {
			if f.label == "name" {
				record[j] = scheme.Name
			} else {
				record[j] = scheme.Style(f.category)
			}
		}
		out[i] = record
	}
	return out, nil
}

// sysDeduceColorScheme is "Sys.deduceColorScheme ()": the name of
// the color scheme in effect.
func (k *Kernel) sysDeduceColorScheme(eval.Val) (eval.Val, error) {
	return k.DeduceColorScheme().Name, nil
}

// sysShowAll is "Sys.showAll ()": every property and its
// current value, sorted by name.
func (k *Kernel) sysShowAll(eval.Val) (eval.Val, error) {
	names := make([]string, 0, len(sysProps))
	for name := range sysProps {
		names = append(names, name)
	}
	slices.Sort(names)
	out := make([]eval.Val, len(names))
	for i, name := range names {
		out[i] = []eval.Val{name, k.showValue(name)}
	}
	return out, nil
}

// sysUnset is "Sys.unset name": restores the property's
// default.
func (k *Kernel) sysUnset(arg eval.Val) (eval.Val, error) {
	rawName, _ := arg.(string)
	name, _, ok := lookupProp(rawName)
	if !ok {
		return nil, unknownProp("unset", rawName)
	}
	if field := k.config.intPropField(name); field != nil {
		*field = intPropDefault(name)
	} else {
		delete(k.config.props, name)
	}
	if name == rangeMaxLengthProp {
		const decimal = 10
		n, _ := new(big.Int).SetString(rangeMaxLengthDefault,
			decimal)
		eval.SetRangeMaxLength(n)
	}
	return unitResult()
}

func unitResult() (eval.Val, error) {
	return core.Unit{}, nil
}
