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
	"slices"
	"strconv"
	"strings"

	"github.com/hydromatic/morel-go/internal/ast"
	"github.com/hydromatic/morel-go/internal/token"
	"github.com/hydromatic/morel-go/internal/types"
	"github.com/hydromatic/morel-go/internal/unify"
)

// Type constructors used in unification terms.
const (
	fnTyCon     = "fn"
	listTyCon   = "list"
	bagTyCon    = "bag"
	recordTyCon = "record"
	tupleTyCon  = "tuple"

	// collectionTyCon is the internal term operator for a
	// collection: collection(elem, orderedness), where orderedness
	// is the atom "ordered" (a list), "unordered" (a bag), or a
	// variable. The "$" prefix keeps it distinct from any
	// user-facing type name. A list and a bag are the same term but
	// for the orderedness argument, so they unify as far as their
	// elements and clash only on orderedness.
	collectionTyCon = "$collection"
	// argTyCon bundles the two orderedness arguments of a meet into
	// one term, so a single constraint can prune on the pair.
	argTyCon      = "$arg"
	orderedName   = "ordered"
	unorderedName = "unordered"
)

// Resolved is the outcome of type deduction: the declaration and
// a type for every node in it.
type Resolved struct {
	Decl    ast.Decl
	TypeMap *TypeMap
	// Warnings are what deduction noticed but did not reject, in
	// source order.
	Warnings []Warning
}

// Deduce infers a type for every node of a declaration, in an
// environment given by bindings and by the overloaded names
// declared so far (overloads may be nil).
func Deduce(sys *types.System, bindings []Binding,
	overloads *OverloadEnv, decl ast.Decl,
) (*Resolved, error) {
	return DeduceFiles(sys, bindings, overloads, decl, nil, nil)
}

// maxRetries bounds the passes that DeduceFiles makes. Each retry
// follows a discovery — a field of a file, or the fields of the
// base of a record modifier — and a discovery is monotonic, so the
// passes cannot go on for ever; the bound is a backstop, not a
// limit we expect to reach.
const maxRetries = 16

// DeduceFiles is Deduce, over an environment that also contains
// the progressive file system that "file" browses.
//
// A field selected from a file is not in the file's type until the
// file has been browsed for it. So a pass that selects an
// undiscovered field discovers it and starts again, against the
// now-wider type. Discovery is monotonic — a file never loses a
// field — so a program that has been typed stays typed.
//
// The fields of the base of a record modifier are discovered the
// same way, and fieldNames carries them from one pass to the next.
// A postfix method call whose receiver only inference types is
// dispatched during the pass, against methods (which may be nil).
func DeduceFiles(sys *types.System, bindings []Binding,
	overloads *OverloadEnv, decl ast.Decl, files *Files,
	methods *MethodRegistry,
) (*Resolved, error) {
	fieldNames := map[ast.Expr][]string{}
	for range maxRetries {
		resolved, learned, err := deduceOnce(sys, bindings,
			overloads, decl, files, fieldNames, methods, false)
		if !learned {
			return resolved, err
		}
	}
	// The bound was reached. Make a last pass, and report whatever
	// it says rather than looping for ever.
	resolved, _, err := deduceOnce(sys, bindings, overloads, decl,
		files, fieldNames, methods, true)
	return resolved, err
}

// deduceOnce makes one pass of type deduction. It reports whether
// the pass discovered a file field or the fields of the base of a
// record modifier, in which case its result is stale and the
// caller should make another pass. The last pass reports no
// discovery, so that it always returns a result or an error.
func deduceOnce(sys *types.System, bindings []Binding,
	overloads *OverloadEnv, decl ast.Decl, files *Files,
	fieldNames map[ast.Expr][]string, methods *MethodRegistry,
	final bool,
) (*Resolved, bool, error) {
	r := &typeResolver{
		sys:          sys,
		u:            unify.New(),
		nodeTerm:     map[ast.Node]unify.Term{},
		files:        files,
		fieldNames:   fieldNames,
		methods:      methods,
		methodCalls:  map[*ast.Apply]ast.Expr{},
		userMethods:  map[string]int{},
		headSubstAt:  -1,
		aliases:      map[string]aliasInfo{},
		recordFields: map[*ast.Record][]labelTerm{},
	}
	var env typeEnv = emptyTypeEnv{}
	if len(bindings) > 0 {
		byName := make(map[string]*Binding, len(bindings))
		for i := range bindings {
			byName[bindings[i].Name] = &bindings[i]
		}
		env = &bindingTypeEnv{parent: env, bindings: byName}
		r.bindings = byName
	}
	env = r.overloadEnv(env, overloads)
	if files != nil {
		// Outermost, so that a local binding of the same name still
		// shadows a file.
		env = &fileTypeEnv{parent: env, files: files, sys: sys}
	}
	var termMap []patTerm
	decl2, err := r.deduceDecl(env, decl, &termMap)
	if err != nil {
		return nil, false, err
	}
	// Browse the file system for the fields this declaration
	// selects. Deduction has collected the selectors but not yet
	// unified, so a discovery can be acted on by starting again,
	// before any type has been reported. The last pass browses too,
	// because the discovery widens the types it reports against.
	widened := r.discoverFileFields()
	if !final && (widened || r.fieldsLearned) {
		return nil, true, nil
	}
	resolved, err := r.unify(sys, decl, decl2)
	if resolved != nil {
		resolved.Warnings = r.warnings
	}
	if !final && r.fieldsLearned {
		// Unification told a record modifier the fields of its base.
		// The tree we have just deduced still contains the record,
		// and the error we may have is a consequence; the caller
		// deduces the declaration again, and this time the modifier
		// can be applied.
		return nil, true, nil
	}
	return resolved, false, err
}

// unify solves the constraints that deducing a declaration
// gathered, and checks the results that could not be checked until
// every type was known.
func (r *typeResolver) unify(sys *types.System, decl ast.Decl,
	decl2 ast.Decl,
) (*Resolved, error) {
	// Unify; if an operator's type is undetermined and it has a
	// preferred type (e.g. int for "+"), apply the preference and
	// unify again.
	for {
		subst, err := r.u.Unify(r.pairs, r.actions,
			r.constraints)
		if err != nil {
			return nil, &Error{
				Span: decl.Span(),
				Msg:  "Cannot deduce type: " + err.Error(),
			}
		}
		again := false
		// A safe selector whose receiver resolved layer by layer
		// may not have deduced its result during unification;
		// retry against the full substitution.
		for len(r.pendingSafe) > 0 {
			ps := r.pendingSafe[0]
			r.pendingSafe = r.pendingSafe[1:]
			// Retry if the result is not yet known in full: it may be
			// a variable, or partly known -- "'b option option", say,
			// where the selector is the argument of "Option.join".
			if len(termVars(subst.Resolve(ps.vResult))) == 0 {
				continue
			}
			t := subst.Resolve(ps.vArg)
			if res := safeFieldTerm(t, ps.name, subst); res != nil {
				r.equiv(ps.vResult, res)
				again = true
				break
			}
		}
		if again {
			continue
		}
		for len(r.preferred) > 0 {
			pt := r.preferred[0]
			r.preferred = r.preferred[1:]
			if _, isVar := subst.Resolve(pt.v).(*unify.Var); isVar {
				r.equiv(pt.v, r.primTerm(pt.prim))
				again = true
				break
			}
		}
		if again {
			continue
		}
		typeMap := &TypeMap{
			sys:         sys,
			nodeTerm:    r.nodeTerm,
			subst:       subst,
			residuals:   subst.Residuals,
			bindings:    r.bindings,
			aliases:     r.aliases,
			methodCalls: r.methodCalls,
		}
		err = r.checkRecordModifiers()
		if err != nil {
			return nil, err
		}
		err = r.checkFieldRefs(typeMap)
		if err != nil {
			return nil, err
		}
		err = r.checkNumericOperators(typeMap)
		if err != nil {
			return nil, err
		}
		err = r.checkOrdinalOrder(subst)
		if err != nil {
			return nil, err
		}
		return &Resolved{Decl: decl2, TypeMap: typeMap}, nil
	}
}

// overloadEnv wraps env with a layer per overloaded name and one
// per registered instance, so a use resolves against the instances
// declared in earlier statements. Each instance gets a fresh
// variable equated to its (polymorphic) type. overloads may be nil.
func (r *typeResolver) overloadEnv(env typeEnv,
	overloads *OverloadEnv,
) typeEnv {
	if overloads == nil {
		return env
	}
	for name, insts := range overloads.instances {
		env = &overTypeEnv{parent: env, name: name}
		for _, inst := range insts {
			instType := inst.Type
			fresh := func() *unify.Var {
				v := r.u.Variable()
				r.equiv(v, r.typeTerm(instType, map[int]*unify.Var{}))
				return v
			}
			env = &instTypeEnv{parent: env, name: name, fresh: fresh}
		}
	}
	return env
}

// numericCall is an application of an overloaded numeric
// operator, to be checked against the operator's overload class
// once unification has resolved its type.
type numericCall struct {
	name  string
	apply *ast.Apply
	// section is whether the operator is applied as a value, as in
	// "(op /) (6, 4)", rather than written infix or prefix.
	section bool
}

// pendingSafeCall is a safe selector avaiting a post-unification
// retry.
type pendingSafeCall struct {
	name    string
	vArg    *unify.Var
	vResult *unify.Var
}

// selectorCall is a field reference "#field arg" (or its "arg
// .field" sugar), to be checked against the resolved type of its
// argument once unification is complete.
type selectorCall struct {
	sel   *ast.RecordSelector
	apply *ast.Apply
}

// checkFieldRefs checks every field reference "#field arg" now
// that unification has resolved its argument's type. An
// argument whose
// type is still a variable is a flex record we cannot resolve; a
// non-record argument cannot have fields; and a record or tuple
// argument must actually contain the field. The three cases carry
// distinct messages and spans (the first two point at the
// argument, the last at the selector).
func (r *typeResolver) checkFieldRefs(m *TypeMap) error {
	for _, call := range r.selectorCalls {
		argType, err := m.TypeOf(call.apply.Arg)
		if err != nil {
			return err
		}
		if call.sel.Safe {
			err := checkSafeFieldRef(call, argType)
			if err != nil {
				return err
			}
			continue
		}
		if _, isVar := argType.(*types.Var); isVar {
			return &Error{
				Span: call.apply.Arg.Span(),
				Msg: "unresolved flex record (can't tell what " +
					"fields there are besides #" + call.sel.Name + ")",
			}
		}
		names := fieldNames(argType)
		if names == nil {
			return &Error{
				Span: call.apply.Arg.Span(),
				Msg: "reference to field " + call.sel.Name +
					" of non-record type " + argType.String(),
			}
		}
		if !slices.Contains(names, call.sel.Name) {
			// The receiver's type need not list a file's entries:
			// "Sys.file" is declared as "{...}" however much has
			// been browsed. The entry itself decides.
			if f := r.fileOf(call.apply.Arg); f != nil &&
				f.Child(call.sel.Name) != nil {
				continue
			}
			return &Error{
				Span: call.sel.Span(),
				Msg: "no field '" + call.sel.Name + "' in type '" +
					argType.String() + "'",
			}
		}
	}
	return nil
}

// checkSafeFieldRef checks a safe selector "arg?.field": the
// receiver must have at least one functor layer (option, list,
// bag, vector), the innermost type must be a record, and the
// record must contain the field.
func checkSafeFieldRef(call selectorCall, argType types.Type,
) error {
	inner, layers := peelSafeFunctors(argType)
	if layers == 0 {
		return &Error{
			Span: call.apply.Arg.Span(),
			Msg: "'?.' applied to non-functor type " +
				argType.String() + " (expected option or list)",
		}
	}
	names := fieldNames(inner)
	if names == nil {
		return &Error{
			Span: call.apply.Arg.Span(),
			Msg: "reference to field " + call.sel.Name +
				" of non-record type " + inner.String(),
		}
	}
	if !slices.Contains(names, call.sel.Name) {
		return &Error{
			Span: call.sel.Span(),
			Msg: "no field '" + call.sel.Name + "' in type '" +
				inner.String() + "'",
		}
	}
	return nil
}

// peelSafeFunctors strips the functor layers a safe selector
// tunnels through, returning the innermost type and how many
// layers were stripped.
func peelSafeFunctors(t types.Type) (types.Type, int) {
	n := 0
	for {
		// lint: sort until '^\t\t}' where '^\t\tcase '
		switch tt := t.(type) {
		case *types.Collection:
			t = tt.Elem
		case *types.List:
			t = tt.Elem
		case *types.Named:
			if len(tt.Args) == 1 && (tt.Name == typeOption ||
				tt.Name == bagTyCon || tt.Name == typeVector) {
				t = tt.Args[0]
				break
			}
			return t, n
		default:
			return t, n
		}
		n++
	}
}

// fieldNames returns the field labels of a record or tuple type
// (a tuple's fields are named "1", "2", ...), or nil if the type
// is not record-like. unit, though the empty record, is a
// primitive here and so counts as non-record.
func fieldNames(t types.Type) []string {
	switch t := t.(type) {
	case *types.Record:
		names := make([]string, len(t.Fields))
		for i, f := range t.Fields {
			names[i] = f.Label
		}
		return names
	case *types.Tuple:
		names := make([]string, len(t.Args))
		for i := range t.Args {
			names[i] = strconv.Itoa(i + 1)
		}
		return names
	default:
		return nil
	}
}

// numericOpDomain gives the types for which each overloaded
// numeric operator is defined (its SML overload class). 'div' and
// 'mod' are integer-and-word; '/' is real-and-decimal, the two types
// closed under division. 'abs' excludes word, which is unsigned.
// 'decimal' is a Morel extension to the classes Standard ML defines.
var numericOpDomain = map[string]map[string]bool{
	absName:  {intName: true, realName: true, decimalName: true},
	opDiv:    {intName: true, wordName: true},
	opDivide: {realName: true, decimalName: true},
	opMinus:  allNumTypes,
	opMod:    {intName: true, wordName: true},
	opNegate: allNumTypes,
	opPlus:   allNumTypes,
	opTimes:  allNumTypes,
}

// allNumTypes is the overload class of the operators that apply to
// every number.
var allNumTypes = map[string]bool{
	intName: true, realName: true, wordName: true, decimalName: true,
}

// checkNumericOperators checks that every application of an
// overloaded numeric operator has a type in the operator's
// overload class, after resolving: the check is by name (a
// rebinding is still checked), the
// outermost bad application reports first, '~' reports its
// operand's span, and a type that is still a variable passes.
func (r *typeResolver) checkNumericOperators(m *TypeMap) error {
	for _, call := range r.numericCalls {
		t, err := m.TypeOf(call.apply)
		if err != nil {
			return err
		}
		if _, isVar := t.(*types.Var); isVar {
			continue
		}
		if numericOpDomain[call.name][t.String()] {
			continue
		}
		span := call.apply.Span()
		if call.section {
			// As in morel-java, a section offers one candidate type
			// for each type the operator is defined for, and none of
			// them fits.
			return &Error{
				Span: span,
				Msg:  "Cannot deduce type: no valid overloads",
			}
		}
		if call.name == opNegate {
			span = call.apply.Arg.Span()
		}
		return &Error{
			Span: span,
			Msg: "operator '" +
				strings.TrimPrefix(call.name, "op ") +
				"' is not defined for type '" +
				t.String() + "'",
		}
	}
	return nil
}

// checkOrdinalOrder checks every use of "ordinal" now that
// unification has resolved the orderedness of its enclosing step.
// "ordinal" numbers rows by their position, so it is meaningful
// only in an ordered step (a list); using it where the step is
// unordered (a bag) is an error.
func (r *typeResolver) checkOrdinalOrder(
	subst *unify.Substitution,
) error {
	for _, use := range r.ordinalUses {
		if !isOrderedAtom(subst.Resolve(use.ord)) {
			return &Error{
				Span: use.span,
				Msg:  "cannot use 'ordinal' in unordered query",
			}
		}
	}
	return nil
}

// patTerm records that a declaration binds a name to a term; the
// caller adds the name to the environment.
type patTerm struct {
	name string
	term unify.Term
	kind ptKind
}

// ptKind distinguishes an ordinary binding from an "over"
// declaration and a "val inst" instance.
type ptKind int

const (
	ptVal ptKind = iota
	ptOver
	ptInst
)

// typeResolver assigns a unification variable to every AST node,
// generates term equivalences from the structure of the tree,
// and hands them to the unifier.
type typeResolver struct {
	// warnings are what this pass noticed but did not reject.
	warnings     []Warning
	sys          *types.System
	u            *unify.Unifier
	bindings     map[string]*Binding
	pairs        []unify.TermPair
	nodeTerm     map[ast.Node]unify.Term
	actions      []unify.VarAction
	constraints  []unify.Constraint
	preferred    []preferredType
	numericCalls []numericCall
	// opCallApply is the application that deduceOpCall built for the
	// operator call it is deducing, so that deduceApply can tell it
	// from an operator section.
	opCallApply   *ast.Apply
	selectorCalls []selectorCall
	tyVarScopes   []map[string]*unify.Var

	// declaringAliases are the names a type declaration is binding,
	// while its bodies are resolved; see deduceTypeDecl.
	declaringAliases map[string]bool
	// pendingSafe holds safe selectors whose result could not be
	// deduced when their receiver's variable first resolved (an
	// inner layer was still open); after unification they are
	// retried against the full substitution.
	pendingSafe []pendingSafeCall
	// computeFrames tracks the enclosing compute clauses: "over"
	// aggregates and "elements" are valid only inside one, and
	// aggregate over the innermost frame's pre-group rows.
	computeFrames []*computeFrame
	// stepOrd is the orderedness of the query step currently being
	// typed, captured when an "ordinal" is used so its legality can
	// be checked once unification has resolved that orderedness.
	stepOrd unify.Term
	// ordinalUses records each "ordinal" reference and the
	// orderedness of the step it appears in; "ordinal" is positional,
	// so it is only valid where that orderedness is a list.
	ordinalUses []ordinalUse
	// files is the progressive file system that "file" browses, or
	// nil in a session that has none.
	files *Files
	// fieldNames gives the field names of an expression a record
	// modifier is applied to, in record-type order. It outlives the
	// pass, which is how a pass that discovers the fields of a base
	// hands them to the next one, which can then apply the modifier.
	fieldNames map[ast.Expr][]string
	// methods dispatches a postfix method call; nil in a session
	// that has no signature. Only calls whose receiver this pass
	// types reach it — MethodRegistry.RewriteDecl has rewritten the
	// rest before the pass began.
	methods *MethodRegistry
	// methodCalls maps a postfix method call to the structure call
	// it desugars to; the core resolver converts that, never the
	// call.
	methodCalls map[*ast.Apply]ast.Expr
	// userMethods names the functions this declaration defines whose
	// first parameter is "self", which may be called as methods. The
	// value is the arity of the tuple parameter whose first element
	// is "self", in which case the receiver splices in, or 0 if the
	// parameter is "self" alone. It is per
	// declaration, as morel-java's is, so a function defined by an
	// earlier statement is not a method in a later one.
	userMethods map[string]int
	// headSubst is the solve that typed the last method receiver
	// the constraints did not obviously type, and headSubstAt the
	// number of constraints it was made from — -1 for no solve yet,
	// and a nil headSubst for one that failed.
	headSubst   *unify.Substitution
	headSubstAt int
	// fieldsLearned records that the fields of a record operand
	// became known during this pass. The tree this pass deduced
	// still contains the record, so the pass is stale and the caller
	// makes another, in which the modifiers that needed those fields
	// can be applied.
	fieldsLearned bool
	// aliases maps an alias term's description -- a name, or, for a
	// checked type that has none, its body and conditions written
	// out -- to what the type map needs to rebuild it.
	aliases map[string]aliasInfo
	// recordFields gives the fields, with their terms, of a record
	// expression, so that a "yield" of a record — directly, or
	// through "let"s the user wrote — can bind them. A record with
	// modifiers has the fields the last modifier produced.
	recordFields map[*ast.Record][]labelTerm
	// unresolvedRecords holds the records whose modifiers this pass
	// could not apply, checked once unification is done: a record
	// whose base's fields never became known is an unresolved flex
	// record.
	unresolvedRecords []*ast.Record
}

// ordinalUse is one reference to "ordinal": the orderedness of the
// enclosing query step and the position of the keyword, checked
// after unification.
type ordinalUse struct {
	ord  unify.Term
	span token.Span
}

// computeFrame is one enclosing compute clause: the pre-group
// element type and orderedness its aggregates range over, and
// whether an "over" argument is being typed (over nests no
// further).
type computeFrame struct {
	elem       unify.Term
	ord        unify.Term
	argEnv     typeEnv
	overActive bool
}

// deduceOver types an aggregate "fn over arg": the argument is
// typed per pre-group row, with the group's keys in scope, and
// the function maps a collection of argument values to the
// result, the collection's kind linked to the input's orderedness
// by the function's kind.
func (r *typeResolver) deduceOver(env typeEnv, call *ast.InfixCall,
	v *unify.Var,
) error {
	if len(r.computeFrames) == 0 {
		return &Error{
			Span: call.Span(),
			Msg:  "'over' is only valid in 'compute'",
		}
	}
	frame := r.computeFrames[len(r.computeFrames)-1]
	if frame.overActive {
		return &Error{
			Span: call.Span(),
			Msg:  "'over' is not valid in 'over'",
		}
	}
	frame.overActive = true
	defer func() { frame.overActive = false }()
	vArg := r.u.Variable()
	err := r.deduceExp(frame.argEnv, call.A1, vArg)
	if err != nil {
		return err
	}
	vAgg := r.u.Variable()
	overloaded, err := r.deduceAggFn(env, call.A0, vAgg)
	if err != nil {
		return err
	}
	cArg := r.u.Variable()
	r.equiv(vAgg, r.fnTerm(cArg, v))
	if overloaded {
		r.equiv(cArg, r.collectionTerm(vArg, r.asOrdVar(frame.ord)))
	} else {
		r.linkAggOrderedness(call.A0, cArg, vArg, frame.ord)
	}
	r.reg(call, v)
	return nil
}

// preferredType records that, if unification leaves v
// undetermined, it should be unified with a primitive type and
// unification retried; this resolves "1 + 2" to int.
type preferredType struct {
	v    *unify.Var
	prim string
}

// equiv declares that a term is equivalent to a variable.
func (r *typeResolver) equiv(v *unify.Var, t unify.Term) {
	if unify.Term(v) != t {
		r.pairs = append(r.pairs,
			unify.TermPair{Left: t, Right: v})
	}
}

// reg registers that a node's type is a variable.
func (r *typeResolver) reg(node ast.Node, v *unify.Var) {
	r.nodeTerm[node] = v
}

// elemTerm is the element term of a list display: the shared
// variable the elements were deduced into, or the type the first
// element was annotated with, where that names a type alias.
//
// An annotation on the first element declares what the elements
// are, as the first element decides the element type itself, so
// "[2: myInt, 3: myInt, 4]" is a "myInt list" and
// "[5, 6: myInt]" is an "int list". An element that merely has an
// alias does not declare one: "[n, j]" is an "int list" where n is
// a "nat" and j an "int", because there the alias meets a
// different type and is weakened.
func (r *typeResolver) elemTerm(args []ast.Expr,
	vElem *unify.Var,
) unify.Term {
	if len(args) == 0 {
		return vElem
	}
	// A conversion declares what it converted to, as an annotation
	// declares what was written; "asOpt" does not, because what it
	// gives back is an option, not the type it asked about.
	switch first := args[0].(type) {
	case *ast.AnnotatedExp:
	case *ast.Cast:
		if first.Opt {
			return vElem
		}
	default:
		return vElem
	}
	first, ok := r.nodeTerm[args[0]]
	if !ok {
		return vElem
	}
	if _, isAlias := aliasTermName(first); !isAlias {
		return vElem
	}
	return first
}

// deduceCast types a conversion, "e as t" or "e asOpt t".
//
// Both are well-typed if the type they convert to unifies with
// the type of the expression -- which, conditions being erased,
// means that every type over one base may be converted to any
// other over that base, and that a conversion between different
// bases is an ordinary type error. Neither is a runtime type
// test: the question they ask is whether a value satisfies a
// condition, never what type a value has.
//
// A conversion displays the type it was asked for, as an
// annotation does; "asOpt" displays that type wrapped in option.
func (r *typeResolver) deduceCast(env typeEnv, e *ast.Cast,
	v *unify.Var,
) error {
	vExp := v
	if e.Opt {
		vExp = r.u.Variable()
		r.equiv(v, optionTerm(vExp))
	}
	term, err := r.astTypeTerm(env, e.Type)
	if err != nil {
		return err
	}
	r.equiv(vExp, term)
	err = r.deduceExp(env, e.Exp, vExp)
	if err != nil {
		return err
	}
	// The type is registered too, so that the core resolver can
	// read the type converted *to* -- which is what is claimed --
	// rather than the meet, or, for "asOpt", the option that wraps
	// it.
	r.reg2(e.Type, term)
	if e.Opt {
		r.regAnnotated(e, optionTerm(term))
	} else {
		r.regAnnotated(e, term)
	}
	return nil
}

// deduceCheckExp types "e check m", which adds a condition to the
// type deduced for e: the counterpart of "as" for a type that is
// not named.
//
// The condition is typed against the type the expression's own
// conditions are written against -- the type its aliases
// abbreviate -- so the base type need never be materialized.
// Typing it against the expression's own type would weaken that
// type: a condition compares the value with something, and where
// an alias meets a different type the meet takes the weaker of the
// two, so writing a condition on a "nat" would take away the
// condition that made it one. A condition is added to what the
// expression already claims, never in place of it.
func (r *typeResolver) deduceCheckExp(env typeEnv,
	e *ast.CheckExp, v *unify.Var,
) error {
	err := r.deduceExp(env, e.Exp, v)
	if err != nil {
		return err
	}
	term, ok := r.nodeTerm[e.Exp]
	if !ok {
		term = v
	}
	// The conditions are typed against the type the expression's
	// own are typed against, the type they abbreviate.
	checks, err := r.typeChecks(env, "", e.Span(),
		unaliasTerm(term), e.Checks)
	if err != nil {
		return err
	}
	// The new conditions sit on top of what the expression already
	// claims, so its term is the body: a named type keeps its name,
	// "positive check i => i < 100", and one that has none reads as
	// a single run, since that is how such a type is written.
	desc := termDesc(term) + ast.UnparseChecks(checks)
	r.reg2(e, r.aliasTerm(desc, "", checks, term))
	return nil
}

// regAnnotated registers the type of an annotated node as the
// annotation's own term, rather than the variable it was equated
// with.
//
// The variable is weakened wherever a type alias in the
// annotation meets what it abbreviates -- "val x: myInt = 5"
// unifies it with the literal's "int" -- and an alias nested in
// the annotation is weakened the same way, so "val ns: nat list =
// [1, 2]" would read "int list". The annotation is what the
// binding was declared to have, and is what it displays.
func (r *typeResolver) regAnnotated(node ast.Node,
	term unify.Term,
) {
	r.reg2(node, term)
}

// reg2 registers that a node's type is a term.
func (r *typeResolver) reg2(node ast.Node, t unify.Term) {
	r.nodeTerm[node] = t
}

// regEquiv registers that a node's type is a term, equivalent to
// the variable.
func (r *typeResolver) regEquiv(node ast.Node, v *unify.Var,
	t unify.Term,
) {
	r.equiv(v, t)
	r.nodeTerm[node] = t
}

func (r *typeResolver) fnTerm(param, result unify.Term) unify.Term {
	return unify.Apply(fnTyCon, param, result)
}

func (r *typeResolver) primTerm(name string) unify.Term {
	return r.u.Atom(name)
}

// collectionTerm is "collection(elem, orderedness)".
func (r *typeResolver) collectionTerm(elem, ord unify.Term,
) unify.Term {
	return unify.Apply(collectionTyCon, elem, ord)
}

// listTerm is a collection of elem that is ordered (a list).
func (r *typeResolver) listTerm(elem unify.Term) unify.Term {
	return r.collectionTerm(elem, r.u.Atom(orderedName))
}

// bagTerm is a collection of elem that is unordered (a bag).
func (r *typeResolver) bagTerm(elem unify.Term) unify.Term {
	return r.collectionTerm(elem, r.u.Atom(unorderedName))
}

// isOrderedAtom reports whether a term is the concrete "ordered"
// atom — the orderedness of a list. A free variable or the
// "unordered" atom is not, and reads back as a bag.
func isOrderedAtom(t unify.Term) bool {
	s, ok := t.(*unify.Sequence)
	return ok && s.Op == orderedName && len(s.Terms) == 0
}

// meetOrderedness constrains o to be the meet of o0 and o1:
// ordered if both are ordered, otherwise unordered. It is a
// constraint whose four candidates prune as o0 and o1 resolve;
// when one remains, it equates o with the result.
func (r *typeResolver) meetOrderedness(o, o0, o1 *unify.Var) {
	ordered := r.u.Atom(orderedName)
	unordered := r.u.Atom(unorderedName)
	arg := r.u.Variable()
	r.equiv(arg, unify.Apply(argTyCon, o0, o1))
	candidate := func(a0, a1, result unify.Term) unify.Candidate {
		return unify.Candidate{
			Term:   unify.Apply(argTyCon, a0, a1),
			Action: unify.Equiv(o, result),
		}
	}
	r.constraints = append(r.constraints, unify.Constraint{
		Arg: arg,
		Candidates: []unify.Candidate{
			candidate(ordered, ordered, ordered),
			candidate(ordered, unordered, unordered),
			candidate(unordered, ordered, unordered),
			candidate(unordered, unordered, unordered),
		},
	})
}

// deduceRaise types "raise e": the argument is an exn; the
// result is free, since a raise never returns.
func (r *typeResolver) deduceRaise(env typeEnv, e *ast.Raise,
	v *unify.Var,
) error {
	vExn := r.u.Variable()
	err := r.deduceExp(env, e.E, vExn)
	if err != nil {
		return err
	}
	r.equiv(vExn, unify.Apply(exnTypeName))
	r.reg(e, v)
	return nil
}

// deduceElements types the "elements" keyword: the enclosing
// compute clause's pre-group rows as a collection.
func (r *typeResolver) deduceElements(e *ast.Elements, v *unify.Var,
) error {
	if len(r.computeFrames) == 0 {
		return &Error{
			Span: e.Span(),
			Msg:  "'elements' is only valid in a 'compute' clause",
		}
	}
	frame := r.computeFrames[len(r.computeFrames)-1]
	r.regEquiv(e, v, r.collectionTerm(frame.elem, frame.ord))
	return nil
}

// ordSubstKey is the subst slot (below any real type-variable
// ordinal) holding an instantiation's shared collection
// orderedness.
const ordSubstKey = -1

// typeTerm converts a type to a term. Type variables become
// unification variables via subst, fresh at their first
// occurrence, so each conversion instantiates a polymorphic type.
func (r *typeResolver) typeTerm(t types.Type,
	subst map[int]*unify.Var,
) unify.Term {
	// lint: sort until '^\t}' where '^\tcase '
	switch t := t.(type) {
	case *types.AliasType:
		// A type alias keeps its name through inference; its first
		// term is what it expands to.
		return r.aliasTerm(aliasKey(t.Name, t.Gen, t.Args, t.Base,
			t.Checks), t.Name, t.Checks,
			r.typeTerm(t.Base, subst))
	case *types.Collection:
		// A collection has free orderedness, so it unifies with a
		// list or a bag; fresh per instantiation, but shared by
		// every collection in one type, so a member such as
		// Relational.iterate is a list function on lists and a bag
		// function on bags.
		ord, ok := subst[ordSubstKey]
		if !ok {
			ord = r.u.Variable()
			subst[ordSubstKey] = ord
		}
		return r.collectionTerm(r.typeTerm(t.Elem, subst), ord)
	case *types.Fn:
		return r.fnTerm(r.typeTerm(t.Param, subst),
			r.typeTerm(t.Result, subst))
	case *types.List:
		return r.listTerm(r.typeTerm(t.Elem, subst))
	case *types.Named:
		if t.Name == bagTyCon && len(t.Args) == 1 {
			return r.bagTerm(r.typeTerm(t.Args[0], subst))
		}
		terms := make([]unify.Term, len(t.Args))
		for i, arg := range t.Args {
			terms[i] = r.typeTerm(arg, subst)
		}
		return unify.Apply(t.Name, terms...)
	case *types.Primitive:
		return r.u.Atom(t.String())
	case *types.Qualified:
		// Instantiating a qualified type: re-create each predicate's
		// overload constraint (with fresh variables for each candidate
		// instance), so that it is resolved or re-deferred at this use
		// site. The predicate's own variables are shared with the base
		// type via subst.
		for _, p := range t.Predicates {
			r.predicateConstraint(p, subst)
		}
		return r.typeTerm(t.Type, subst)
	case *types.Record:
		n := len(t.Fields)
		if t.Progressive {
			n++
		}
		labels := make([]string, 0, n)
		terms := make([]unify.Term, 0, n)
		for _, f := range t.Fields {
			labels = append(labels, f.Label)
			terms = append(terms, r.typeTerm(f.Type, subst))
		}
		if t.Progressive {
			// The mark sorts last, and keeps "{...}" from becoming
			// the empty record, which is unit.
			labels = append(labels, progressiveLabel)
			terms = append(terms, r.primTerm(unitName))
		}
		return unify.Apply(recordLabel(labels), terms...)
	case *types.Tuple:
		terms := make([]unify.Term, len(t.Args))
		for i, arg := range t.Args {
			terms[i] = r.typeTerm(arg, subst)
		}
		return unify.Apply(tupleTyCon, terms...)
	case *types.Var:
		v, ok := subst[t.Ordinal]
		if !ok {
			v = r.u.Variable()
			subst[t.Ordinal] = v
		}
		return v
	default:
		panic("cannot convert type " + t.String())
	}
}

// predicateConstraint re-creates a qualified type's predicate as an
// overload constraint, with fresh variables for each candidate
// instance; the predicate's own variables are shared with the base
// type through subst.
func (r *typeResolver) predicateConstraint(p types.Predicate,
	subst map[int]*unify.Var,
) {
	fn, ok := p.Type.(*types.Fn)
	if !ok {
		return
	}
	argVar := r.u.Variable()
	resultVar := r.u.Variable()
	r.equiv(argVar, r.typeTerm(fn.Param, subst))
	r.equiv(resultVar, r.typeTerm(fn.Result, subst))
	argResults := make([]unify.TermPair, len(p.Candidates))
	for i, cand := range p.Candidates {
		cfn, ok := cand.(*types.Fn)
		if !ok {
			continue
		}
		// Fresh variable scope per candidate.
		cSub := map[int]*unify.Var{}
		vP := r.u.Variable()
		vR := r.u.Variable()
		r.equiv(vP, r.typeTerm(cfn.Param, cSub))
		r.equiv(vR, r.typeTerm(cfn.Result, cSub))
		argResults[i] = unify.TermPair{Left: vP, Right: vR}
	}
	r.constraints = append(r.constraints,
		unify.OverloadNamed(p.Name, argVar, resultVar, argResults))
}

// instantiateSchemePredicate re-creates, at a use of a let-generalized
// qualified binding, the overload constraint for one of its predicates.
// It mirrors the *types.Qualified case of typeTerm, but works from the
// predicate's resolved terms rather than a types.Type: the argument and
// result share the binding's generalizable variables (via fresh, the
// per-use renaming built by schemeTypeEnv.get), while each candidate is
// copied in its own fresh variable scope. The resulting constraint is
// resolved (or re-deferred) against this use's now-concrete argument,
// exactly as at top level.
func (r *typeResolver) instantiateSchemePredicate(p schemePredicate,
	fresh map[*unify.Var]unify.Term,
) {
	argVar := r.u.Variable()
	resultVar := r.u.Variable()
	r.equiv(argVar, freshTerm(p.arg, fresh))
	r.equiv(resultVar, freshTerm(p.result, fresh))
	argResults := make([]unify.TermPair, len(p.candidates))
	for i, cand := range p.candidates {
		// Fresh variable scope per candidate: every variable is renamed.
		cSet := map[*unify.Var]bool{}
		collectVars(cand.arg, cSet)
		collectVars(cand.result, cSet)
		cSub := make(map[*unify.Var]unify.Term, len(cSet))
		for v := range cSet {
			cSub[v] = r.u.Variable()
		}
		vP := r.u.Variable()
		vR := r.u.Variable()
		r.equiv(vP, freshTerm(cand.arg, cSub))
		r.equiv(vR, freshTerm(cand.result, cSub))
		argResults[i] = unify.TermPair{Left: vP, Right: vR}
	}
	r.constraints = append(r.constraints,
		unify.OverloadNamed(p.name, argVar, resultVar, argResults))
}

// astTypeTerm converts a type annotation to a term, in the
// environment the annotation appears in. A type variable resolves
// in the innermost annotation scope, created if absent, so
// annotations within one declaration share their type variables.
func (r *typeResolver) astTypeTerm(env typeEnv, t ast.Type) (
	unify.Term, error,
) {
	// lint: sort until '^\t}' where '^\tcase '
	switch t := t.(type) {
	case *ast.AttributedType:
		// An attribute is inert; the type is the type it decorates.
		return r.astTypeTerm(env, t.Type)
	case *ast.CheckedType:
		// A condition is typed against its base, and the base has
		// to be materialized to do that, which a "typeof" cannot be
		// at the point a type is converted. (One in a "type" or
		// "datatype" declaration does work: there the expression it
		// names can be deduced on its own.)
		if exp, isTypeof := t.Type.(*ast.ExpressionType); isTypeof {
			return nil, &Error{
				Span: exp.Span(),
				Msg:  "'typeof' is not supported here",
			}
		}
		// A checked type is an alias with conditions and no name;
		// its first term is what it erases to, so the unifier
		// head-reduces it as it does any other alias.
		body, err := r.astTypeTerm(env, t.Type)
		if err != nil {
			return nil, err
		}
		// A condition written here is typed here, as one written on
		// a declaration is typed there, so that the core resolver
		// has a type for every node of it.
		checks, err := r.typeChecks(env, "", t.Span(), body,
			t.Checks)
		if err != nil {
			return nil, err
		}
		t.Checks = checks
		desc := ast.UnparseType(t.Type) + ast.UnparseChecks(checks)
		return r.aliasTerm(desc, "", checks, body), nil
	case *ast.ExpressionType:
		// "typeof exp" names the type exp was *shown* to have,
		// conditions and all, so an annotation that uses it claims
		// what that type claims. Returning the variable would give
		// the type inference reduced it to: the variable is weakened
		// wherever it meets what an alias abbreviates, and the claim
		// would go with it.
		v := r.u.Variable()
		err := r.deduceExp(env, t.Exp, v)
		if err != nil {
			return nil, err
		}
		if term, ok := r.nodeTerm[t.Exp]; ok {
			return term, nil
		}
		return v, nil
	case *ast.FnType:
		param, err := r.astTypeTerm(env, t.Param)
		if err != nil {
			return nil, err
		}
		result, err := r.astTypeTerm(env, t.Result)
		if err != nil {
			return nil, err
		}
		return r.fnTerm(param, result), nil
	case *ast.NamedType:
		return r.astNamedTerm(env, t)
	case *ast.RecordType:
		fields := make([]labelTerm, len(t.Fields))
		for i, f := range t.Fields {
			term, err := r.astTypeTerm(env, f.Type)
			if err != nil {
				return nil, err
			}
			fields[i] = labelTerm{label: f.Label, term: term}
		}
		sortFields(fields)
		return r.recordTerm(fields), nil
	case *ast.TupleType:
		terms := make([]unify.Term, len(t.Args))
		for i, arg := range t.Args {
			term, err := r.astTypeTerm(env, arg)
			if err != nil {
				return nil, err
			}
			terms[i] = term
		}
		return r.tupleTerm(terms), nil
	case *ast.TyVar:
		if len(r.tyVarScopes) == 0 {
			return r.u.Variable(), nil
		}
		scope := r.tyVarScopes[len(r.tyVarScopes)-1]
		tv, ok := scope[t.Name]
		if !ok {
			tv = r.u.Variable()
			scope[t.Name] = tv
		}
		return tv, nil
	default:
		return nil, &Error{
			Span: t.Span(),
			Msg: "cannot deduce type for annotation " +
				t.Op().String(),
		}
	}
}

// inBasis reports whether a name is bound by the standard basis:
// bound before any user declaration, and so not re-bindable out
// from under a checked type's condition.
func (r *typeResolver) inBasis(name string) bool {
	b, ok := r.bindings[name]
	return ok && b.Basis
}

// aliasTyCon is the operator prefix of a type-alias term.
const aliasTyCon = "$alias:"

// aliasKey is how a type is named where types are terms. A named
// alias is named by its name and which declaration of it this is;
// one that has none is written out in full, and there is nothing
// to collide.
func aliasKey(name string, gen int, args []types.Type,
	base types.Type, checks []*ast.Fn,
) string {
	if name == "" {
		return types.AliasDesc(name, args, base, checks)
	}
	return types.AliasKey(name, gen)
}

// aliasInfo is what a type map needs to rebuild an alias term as
// a type: the name the alias was written as -- empty for a checked
// type that has none -- and its conditions.
type aliasInfo struct {
	name   string
	checks []*ast.Fn
}

// aliasTerm builds the term of a type alias, and registers what
// its description stands for. The first argument is the expanded
// body, so that the unifier can head-reduce by taking it; the rest
// are the alias's own arguments, which the type map needs to
// rebuild the type.
//
// The description is what distinguishes one alias from another: a
// name, or, for a checked type that has none, its body and
// conditions written out. Two checked types are the same type when
// their conditions are textually equal, and this is where that is
// decided.
func (r *typeResolver) aliasTerm(desc, name string,
	checks []*ast.Fn, body unify.Term,
) unify.Term {
	r.aliases[desc] = aliasInfo{name: name, checks: checks}
	return unify.Apply(aliasTyCon+desc, body)
}

// aliasTermName returns the description of an alias term, and
// whether the term is one.
func aliasTermName(t unify.Term) (string, bool) {
	s, ok := t.(*unify.Sequence)
	if !ok || !strings.HasPrefix(s.Op, aliasTyCon) {
		return "", false
	}
	return strings.TrimPrefix(s.Op, aliasTyCon), true
}

// unaliasTerm expands a term until it is not an alias term. Every
// read of a term's structure goes through it, so that an alias
// wrapping a record or a collection reads as what it abbreviates.
func unaliasTerm(t unify.Term) unify.Term {
	for {
		s, ok := t.(*unify.Sequence)
		if !ok || !strings.HasPrefix(s.Op, aliasTyCon) {
			return t
		}
		t = s.Terms[0]
	}
}

// astNamedTerm converts a named type annotation: a primitive, a
// list, or an instance of a datatype.
func (r *typeResolver) astNamedTerm(env typeEnv,
	t *ast.NamedType,
) (unify.Term, error) {
	if alias, ok := r.sys.LookupAlias(t.Name); ok &&
		len(alias.TyVars) == len(t.Args) {
		subst := make(map[string]ast.Type, len(alias.TyVars))
		for i, tv := range alias.TyVars {
			subst[tv] = t.Args[i]
		}
		body, err := r.astTypeTerm(env,
			ast.SubstituteType(alias.Body, subst))
		if err != nil {
			return nil, err
		}
		if len(t.Args) > 0 {
			// A parameterized alias is a type function: applying it
			// substitutes and expands, and what is left is the body.
			return body, nil
		}
		return r.aliasTerm(types.AliasKey(t.Name, alias.Gen),
			t.Name, alias.Checks, body), nil
	}
	terms := make([]unify.Term, len(t.Args))
	for i, arg := range t.Args {
		term, err := r.astTypeTerm(env, arg)
		if err != nil {
			return nil, err
		}
		terms[i] = term
	}
	if t.Name == listTyCon && len(terms) == 1 {
		return r.listTerm(terms[0]), nil
	}
	if t.Name == bagTyCon && len(terms) == 1 {
		return r.bagTerm(terms[0]), nil
	}
	if internal, arity, ok := r.sys.DatatypeInternal(t.Name); ok &&
		arity == len(terms) {
		return unify.Apply(internal, terms...), nil
	}
	if len(terms) == 0 && r.sys.Lookup(t.Name) != nil {
		return r.u.Atom(t.Name), nil
	}
	// A known type constructor given the wrong number of arguments
	// (e.g. "int pair" for a two-parameter alias) is an arity error,
	// not an unbound constructor.
	if expected, ok := r.typeConstructorArity(t.Name); ok {
		return nil, &Error{
			Span: t.Span(),
			Msg: "type constructor " + t.Name + " given " +
				strconv.Itoa(len(terms)) + " argument" +
				plural(len(terms)) + ", wants " +
				strconv.Itoa(expected),
		}
	}
	return nil, &Error{
		Span: t.Span(),
		Msg:  "unbound type constructor: " + t.Name,
	}
}

// typeConstructorArity returns the number of type arguments a named
// type constructor expects, and whether the name is a known
// constructor (an alias, datatype, the list or bag, or a nullary
// type).
func (r *typeResolver) typeConstructorArity(name string) (int, bool) {
	if alias, ok := r.sys.LookupAlias(name); ok {
		return len(alias.TyVars), true
	}
	if arity, ok := r.sys.DatatypeArity(name); ok {
		return arity, true
	}
	if name == listTyCon || name == bagTyCon {
		return 1, true
	}
	if r.sys.Lookup(name) != nil {
		return 0, true
	}
	return 0, false
}

// plural is "s" unless n is 1, for pluralizing a count in a message.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func (r *typeResolver) deduceDecl(env typeEnv, decl ast.Decl,
	termMap *[]patTerm,
) (ast.Decl, error) {
	// lint: sort until '^	}' where '^	case '
	switch d := decl.(type) {
	case *ast.AttributedDecl:
		// An attribute is inert; the declaration is its operand.
		// The result keeps the attributes, so that the parse tree
		// still shows them.
		inner, err := r.deduceDecl(env, d.Decl, termMap)
		if err != nil {
			return nil, err
		}
		r.nodeTerm[decl] = r.primTerm(unitName)
		return ast.NewAttributedDecl(d.Span(), inner, d.Attrs), nil
	case *ast.DatatypeDecl:
		return r.deduceDatatypeDecl(d, termMap)
	case *ast.FloatingAttrDecl:
		// A floating attribute declares nothing.
		r.nodeTerm[decl] = r.primTerm(unitName)
		return decl, nil
	case *ast.FunDecl:
		r.registerUserMethods(d)
		valDecl, err := funToVal(d)
		if err != nil {
			return nil, err
		}
		return r.deduceValDecl(env, valDecl, termMap)
	case *ast.OverDecl:
		*termMap = append(*termMap,
			patTerm{name: d.Pat.Name, kind: ptOver})
		r.nodeTerm[decl] = r.primTerm(unitName)
		return decl, nil
	case *ast.TypeDecl:
		return r.deduceTypeDecl(env, d)
	case *ast.ValDecl:
		return r.deduceValDecl(env, d, termMap)
	default:
		return nil, &Error{
			Span: decl.Span(),
			Msg: "cannot deduce type for " +
				decl.Op().String(),
		}
	}
}

func (r *typeResolver) deduceValDecl(env typeEnv,
	decl *ast.ValDecl, termMap *[]patTerm,
) (ast.Decl, error) {
	// "val inst foo = e" records e as an instance of the overloaded
	// name foo, rather than binding foo as an ordinary value.
	if decl.Inst {
		for _, b := range decl.Binds {
			idPat, ok := b.Pat.(*ast.IDPat)
			if !ok {
				return nil, &Error{
					Span: b.Span(),
					Msg:  cannotConvertValInst,
				}
			}
			vPat := r.u.Variable()
			err := r.deduceValBind(env, b, &[]patTerm{}, vPat)
			if err != nil {
				return nil, err
			}
			*termMap = append(*termMap, patTerm{
				name: idPat.Name, term: vPat, kind: ptInst,
			})
		}
		r.nodeTerm[decl] = r.primTerm(unitName)
		return decl, nil
	}
	// If recursive, bind each name (presumably a function) to
	// its type variable before deducing the expressions' types.
	env2 := env
	vPats := make([]*unify.Var, len(decl.Binds))
	for i, b := range decl.Binds {
		vPats[i] = r.u.Variable()
		if decl.Rec {
			if idPat, ok := b.Pat.(*ast.IDPat); ok {
				env2 = bind(env2, idPat.Name, vPats[i])
			}
		}
	}
	for i, b := range decl.Binds {
		err := r.deduceValBind(env2, b, termMap, vPats[i])
		if err != nil {
			return nil, err
		}
	}
	r.nodeTerm[decl] = r.primTerm(unitName)
	return decl, nil
}

// deduceChecks types the conditions of a checked type, and
// rejects the two shapes that cannot carry one.
//
// A condition is a function from the type it constrains to bool.
// It sees that type as the type it abbreviates: the value has not
// yet been admitted to the checked type, so the condition may not
// be assumed of it.
func (r *typeResolver) deduceChecks(env typeEnv,
	b *ast.TypeBind,
) error {
	if len(b.Checks) == 0 {
		return nil
	}
	if len(b.TyVars) > 0 {
		// A parameterized alias is a type function, which expands at
		// each use, so there is no type for a condition to be about.
		return &Error{
			Span: b.Span,
			Msg:  "cannot check parameterized type '" + b.Name + "'",
		}
	}
	base, err := r.astTypeTerm(env, b.Type)
	if err != nil {
		return err
	}
	checks, err := r.typeChecks(env, b.Name, b.Span, base, b.Checks)
	if err != nil {
		return err
	}
	// The declaration keeps the conditions the compiler made of it,
	// and so does the alias it declared. This is not a second
	// declaration of the name -- the same conditions, compiled --
	// so it must not count as one.
	b.Checks = checks
	r.sys.SetAliasChecks(b.Name, checks)
	return nil
}

// typeChecks types each condition as a function from base to
// bool, in an environment that admits only the standard basis.
// name is the checked type's, and is empty for one that has none.
func (r *typeResolver) typeChecks(env typeEnv, name string,
	span token.Span, base unify.Term, checks []*ast.Fn,
) ([]*ast.Fn, error) {
	closed := &closedTypeEnv{parent: env}
	out := make([]*ast.Fn, len(checks))
	for i, c := range checks {
		v := r.u.Variable()
		r.equiv(v, r.fnTerm(base, r.primTerm(boolName)))
		err := r.deduceExp(closed, c, v)
		if err != nil {
			if closed.offender != "" {
				what := "condition"
				if name != "" {
					what += " of checked type '" + name + "'"
				}
				return nil, &Error{
					Span: span,
					Msg: what + " is not closed; it refers to '" +
						closed.offender + "'",
				}
			}
			return nil, err
		}
		out[i] = r.desugaredCheck(c, v)
	}
	return out, nil
}

// desugaredCheck returns a condition with each postfix method call
// replaced by the call it desugars to, or the condition itself
// where none was.
//
// A condition is kept in the type, and echoed from there, so what
// is kept must be what the compiler made of it: "ds.length ()" is
// a call of "Bag.length", and reads as one. morel-java rewrites
// the tree as it types it, and every later reader sees the
// rewritten form; morel-go types without rewriting and records the
// desugaring beside the call, so the rewrite is done here, once,
// where the result is about to outlive the statement.
func (r *typeResolver) desugaredCheck(c *ast.Fn,
	v *unify.Var,
) *ast.Fn {
	matches := make([]*ast.Match, len(c.Matches))
	changed := false
	for i, m := range c.Matches {
		exp := r.desugarExp(m.Exp)
		matches[i] = m
		if exp != m.Exp {
			matches[i] = ast.NewMatch(m.Span(), m.Pat, exp)
			changed = true
		}
	}
	if !changed {
		return c
	}
	c2 := ast.NewFn(c.Span(), matches)
	// The rewritten condition has the type the written one had; the
	// core resolver reads it from the node it is given.
	r.reg2(c2, v)
	return c2
}

func (r *typeResolver) deduceValBind(env typeEnv,
	bind *ast.ValBind, termMap *[]patTerm, vPat *unify.Var,
) error {
	// Type variables in this binding's annotations share one
	// scope, so in "fun f (x: 'a) (y: 'a) = ..." both 'a are the
	// same type.
	r.tyVarScopes = append(r.tyVarScopes,
		map[string]*unify.Var{})
	defer func() {
		r.tyVarScopes = r.tyVarScopes[:len(r.tyVarScopes)-1]
	}()
	err := r.deducePat(env, bind.Pat, termMap, nil, vPat)
	if err != nil {
		return err
	}
	err = r.deduceExp(env, bind.Exp, vPat)
	if err != nil {
		return err
	}
	r.nodeTerm[bind] = r.primTerm(unitName)
	return nil
}

// deduceConPat handles the application of a constructor to a
// pattern, e.g. "SOME x". The constructor's argument and result
// types share one instantiation, so "SOME x" has type
// "'a option" where "x" has type "'a".
func (r *typeResolver) deduceConPat(env typeEnv,
	pat *ast.ConPat, termMap *[]patTerm, v *unify.Var,
) error {
	tc, ok := r.sys.LookupTyCon(pat.Name)
	if !ok || tc.Arg == nil {
		return &Error{
			Span: pat.NameSpan,
			Msg: "unbound constructor: " +
				pat.Name,
		}
	}
	vArg := r.u.Variable()
	err := r.deducePat(env, pat.Arg, termMap, nil, vArg)
	if err != nil {
		return err
	}
	subst := map[int]*unify.Var{}
	r.equiv(vArg, r.typeTerm(tc.Arg, subst))
	r.regEquiv(pat, v, r.typeTerm(tc.Result, subst))
	return nil
}

// deduceDatatypeDecl registers the declared datatypes and their
// constructors, and binds each constructor as a value. The
// datatypes are registered before any constructor argument type
// is converted, so constructors may refer to their own datatype
// (or a sibling's) recursively.
func (r *typeResolver) deduceDatatypeDecl(decl *ast.DatatypeDecl,
	termMap *[]patTerm,
) (ast.Decl, error) {
	internals := make([]string, len(decl.Binds))
	for i, b := range decl.Binds {
		internals[i] = r.sys.DeclareDatatype(b.Name, len(b.TyVars))
	}
	for bi, b := range decl.Binds {
		args := make([]types.Type, len(b.TyVars))
		tyVars := map[string]int{}
		for i, tv := range b.TyVars {
			args[i] = r.sys.Var(i)
			tyVars[tv] = i
		}
		result := r.sys.Named(internals[bi], args...)
		for _, c := range b.Cons {
			var argType types.Type
			var surfaceType types.Type
			if c.Of != nil {
				// A type variable in a constructor's argument must be
				// bound by the datatype's head.
				if tv := unboundTyVar(c.Of, tyVars); tv != nil {
					return nil, &Error{
						Span: tv.Span(),
						Msg: "unbound type variable in type " +
							"declaration: " + tv.Name,
					}
				}
				// The datatypes of the group are registered above, so
				// a constructor may name its own datatype, or a
				// sibling's, recursively.
				err := r.checkTypeNames(c.Of)
				if err != nil {
					return nil, err
				}
				t, err := r.sys.FromAST(c.Of, tyVars)
				if err != nil {
					return nil, &Error{
						Span: decl.Span(),
						Msg:  err.Error(),
					}
				}
				argType = t
				// The type as written, so that a condition a
				// constructor was declared to hold reaches the check
				// made where it is applied.
				surface, serr := r.sys.SurfaceFromAST(c.Of, tyVars)
				if serr == nil && surface != argType {
					surfaceType = surface
				}
			}
			r.sys.DeclareTyConSurface(c.Name, argType, result,
				surfaceType)
			conType := result
			if argType != nil {
				conType = r.sys.Fn(argType, result)
			}
			*termMap = append(*termMap, patTerm{
				name: c.Name,
				term: r.typeTerm(conType, map[int]*unify.Var{}),
			})
		}
	}
	r.nodeTerm[decl] = r.primTerm(unitName)
	return decl, nil
}

// deduceTypeDecl registers each type alias so later types can use
// it. An alias is transparent: it is expanded wherever it appears.
//
// A "type" declaration is not recursive, and the bindings of a
// "type ... and ..." group are simultaneous, so every body is
// resolved against the environment in effect before the
// declaration; only then are the new aliases registered. A name in
// a body therefore means an existing definition -- a prior alias is
// expanded, and a name that is not already a type (including the one
// being declared) is an "unbound type constructor" error, as in
// Standard ML. The resolved body replaces the written one, so the
// shell echoes the expanded form.
func (r *typeResolver) deduceTypeDecl(env typeEnv,
	decl *ast.TypeDecl,
) (ast.Decl, error) {
	// The names this declaration binds. A body that names one of
	// them means the alias of that name as it was before -- what
	// makes "type t = t" the previous t -- so such a name is
	// expanded here rather than kept, or the alias would refer to
	// itself.
	declaring := make(map[string]bool, len(decl.Binds))
	for _, b := range decl.Binds {
		declaring[b.Name] = true
	}
	r.declaringAliases = declaring
	defer func() { r.declaringAliases = nil }()
	resolved := make([]ast.Type, len(decl.Binds))
	for i, b := range decl.Binds {
		// As in a datatype, a type variable in the body must be one
		// of the alias's parameters: "type my_list = 'a list" is an
		// error.
		bound := make(map[string]int, len(b.TyVars))
		for j, tv := range b.TyVars {
			bound[tv] = j
		}
		if tv := unboundTyVar(b.Type, bound); tv != nil {
			return nil, &Error{
				Span: tv.Span(),
				Msg: "unbound type variable in type declaration: " +
					tv.Name,
			}
		}
		body, err := r.resolveTypeBody(b.Type)
		if err != nil {
			return nil, err
		}
		resolved[i] = body
	}
	for i := range decl.Binds {
		decl.Binds[i].Type = resolved[i]
		r.sys.DeclareAlias(decl.Binds[i].Name, decl.Binds[i].TyVars,
			resolved[i], decl.Binds[i].Checks)
	}
	for i := range decl.Binds {
		err := r.deduceChecks(env, &decl.Binds[i])
		if err != nil {
			return nil, err
		}
	}
	r.nodeTerm[decl] = r.primTerm(unitName)
	return decl, nil
}

// resolveTypeBody resolves a type-alias body against the current
// environment (the definitions before the declaration), expanding
// prior aliases and rejecting any name that is not already a type.
// The alias's own type variables pass through unchanged.
func (r *typeResolver) resolveTypeBody(t ast.Type) (ast.Type, error) {
	// lint: sort until '^\t}' where '^\tcase '
	switch n := t.(type) {
	case *ast.FnType:
		param, err := r.resolveTypeBody(n.Param)
		if err != nil {
			return nil, err
		}
		result, err := r.resolveTypeBody(n.Result)
		if err != nil {
			return nil, err
		}
		return ast.NewFnType(n.Span(), param, result), nil
	case *ast.NamedType:
		return r.resolveNamedType(n)
	case *ast.RecordType:
		fields := make([]ast.TypeField, len(n.Fields))
		for i, f := range n.Fields {
			ft, err := r.resolveTypeBody(f.Type)
			if err != nil {
				return nil, err
			}
			fields[i] = ast.TypeField{Label: f.Label, Type: ft}
		}
		return ast.NewRecordType(n.Span(), fields), nil
	case *ast.TupleType:
		args, err := r.resolveTypeArgs(n.Args)
		if err != nil {
			return nil, err
		}
		return ast.NewTupleType(n.Span(), args), nil
	default:
		return t, nil
	}
}

// resolveNamedType resolves a named type in an alias body: it
// expands a prior alias, keeps a datatype, list, bag, or nullary
// type (with resolved arguments), and rejects an unknown or
// wrong-arity constructor.
func (r *typeResolver) resolveNamedType(n *ast.NamedType) (ast.Type,
	error,
) {
	args, err := r.resolveTypeArgs(n.Args)
	if err != nil {
		return nil, err
	}
	if alias, ok := r.sys.LookupAlias(n.Name); ok &&
		len(alias.TyVars) == len(args) {
		if len(args) == 0 && !r.declaringAliases[n.Name] {
			// A nullary alias keeps its name in the body of
			// another, so "type nats = nat2 list" is a list of
			// "nat2" and not of what nat2 abbreviates. A
			// parameterized one is a type function, and applying
			// it substitutes and expands.
			return n, nil
		}
		subst := make(map[string]ast.Type, len(alias.TyVars))
		for i, tv := range alias.TyVars {
			subst[tv] = args[i]
		}
		return ast.SubstituteType(alias.Body, subst), nil
	}
	if !r.knownTypeName(n.Name, len(args)) {
		return nil, r.typeNameError(n)
	}
	return ast.NewNamedType(n.Span(), n.Name, args), nil
}

// knownTypeName reports whether name, given nArgs arguments, is a
// type constructor of the current environment: an alias, a
// datatype, "list" or "bag", or a nullary type.
func (r *typeResolver) knownTypeName(name string, nArgs int) bool {
	if alias, ok := r.sys.LookupAlias(name); ok &&
		len(alias.TyVars) == nArgs {
		return true
	}
	if arity, ok := r.sys.DatatypeArity(name); ok && arity == nArgs {
		return true
	}
	if (name == listTyCon || name == bagTyCon) && nArgs == 1 {
		return true
	}
	return nArgs == 0 && r.sys.Lookup(name) != nil
}

// typeNameError is the error for a named type that
// knownTypeName rejects: a wrong arity if the name is a type
// constructor of some other arity, and an unbound name otherwise.
func (r *typeResolver) typeNameError(n *ast.NamedType) error {
	if expected, ok := r.typeConstructorArity(n.Name); ok {
		return &Error{
			Span: n.Span(),
			Msg: "type constructor " + n.Name + " given " +
				strconv.Itoa(len(n.Args)) + " argument" +
				plural(len(n.Args)) + ", wants " +
				strconv.Itoa(expected),
		}
	}
	return &Error{
		Span: n.Span(),
		Msg:  "unbound type constructor: " + n.Name,
	}
}

// checkTypeNames rejects a named type within t that is not a type
// constructor of the current environment, or that is given the
// wrong number of arguments. Unlike resolveTypeBody it leaves t
// alone; the declaration that holds it converts it itself.
func (r *typeResolver) checkTypeNames(t ast.Type) error {
	// lint: sort until '^\t}' where '^\tcase '
	switch n := t.(type) {
	case *ast.FnType:
		err := r.checkTypeNames(n.Param)
		if err != nil {
			return err
		}
		return r.checkTypeNames(n.Result)
	case *ast.NamedType:
		for _, a := range n.Args {
			err := r.checkTypeNames(a)
			if err != nil {
				return err
			}
		}
		if !r.knownTypeName(n.Name, len(n.Args)) {
			return r.typeNameError(n)
		}
	case *ast.RecordType:
		for _, f := range n.Fields {
			err := r.checkTypeNames(f.Type)
			if err != nil {
				return err
			}
		}
	case *ast.TupleType:
		for _, a := range n.Args {
			err := r.checkTypeNames(a)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveTypeArgs resolves each type argument of a named or
// composite type against the environment before the declaration.
func (r *typeResolver) resolveTypeArgs(args []ast.Type) ([]ast.Type,
	error,
) {
	out := make([]ast.Type, len(args))
	for i, a := range args {
		ra, err := r.resolveTypeBody(a)
		if err != nil {
			return nil, err
		}
		out[i] = ra
	}
	return out, nil
}

// unboundTyVar returns the first type variable in t that is not in
// the bound set, or nil if every variable is bound. It is used to
// reject a datatype constructor whose argument mentions a type
// variable the datatype's head does not declare.
func unboundTyVar(t ast.Type, bound map[string]int) *ast.TyVar {
	// lint: sort until '^\t}' where '^\tcase '
	switch n := t.(type) {
	case *ast.FnType:
		if tv := unboundTyVar(n.Param, bound); tv != nil {
			return tv
		}
		return unboundTyVar(n.Result, bound)
	case *ast.NamedType:
		for _, a := range n.Args {
			if tv := unboundTyVar(a, bound); tv != nil {
				return tv
			}
		}
	case *ast.RecordType:
		for _, f := range n.Fields {
			if tv := unboundTyVar(f.Type, bound); tv != nil {
				return tv
			}
		}
	case *ast.TupleType:
		for _, a := range n.Args {
			if tv := unboundTyVar(a, bound); tv != nil {
				return tv
			}
		}
	case *ast.TyVar:
		if _, ok := bound[n.Name]; !ok {
			return n
		}
	}
	return nil
}

// deducePat types a pattern, in the environment it appears in —
// which an annotation that uses "typeof" resolves against.
func (r *typeResolver) deducePat(env typeEnv, pat ast.Pat,
	termMap *[]patTerm, labelNames []string, v *unify.Var,
) error {
	// lint: sort until '^\t}' where '^\tcase '
	switch p := pat.(type) {
	case *ast.AnnotatedPat:
		term, err := r.astTypeTerm(env, p.Type)
		if err != nil {
			return err
		}
		r.equiv(v, term)
		err = r.deducePat(env, p.Pat, termMap, nil, v)
		if err != nil {
			return err
		}
		r.regAnnotated(pat, term)
		return nil
	case *ast.AsPat:
		// "name as p": the name and the sub-pattern both have the
		// matched value's type.
		*termMap = append(*termMap, patTerm{name: p.Name, term: v})
		err := r.deducePat(env, p.Pat, termMap, nil, v)
		if err != nil {
			return err
		}
		r.reg(pat, v)
		return nil
	case *ast.ConPat:
		return r.deduceConPat(env, p, termMap, v)
	case *ast.ConsPat:
		vElem := r.u.Variable()
		vList := r.u.Variable()
		err := r.deducePat(env, p.A0, termMap, nil, vElem)
		if err != nil {
			return err
		}
		err = r.deducePat(env, p.A1, termMap, nil, vList)
		if err != nil {
			return err
		}
		lt := r.listTerm(vElem)
		r.equiv(vList, lt)
		r.regEquiv(pat, v, lt)
		return nil
	case *ast.IDPat:
		if tc, ok := r.sys.LookupTyCon(p.Name); ok {
			// A constant constructor, e.g. NONE; it binds
			// nothing.
			r.regEquiv(pat, v,
				r.typeTerm(tc.Result, map[int]*unify.Var{}))
			return nil
		}
		*termMap = append(*termMap,
			patTerm{name: p.Name, term: v})
		r.reg(pat, v)
		return nil
	case *ast.ListPat:
		vElem := r.u.Variable()
		for _, arg := range p.Args {
			err := r.deducePat(env, arg, termMap, nil, vElem)
			if err != nil {
				return err
			}
		}
		r.regEquiv(pat, v, r.listTerm(vElem))
		return nil
	case *ast.LiteralPat:
		return r.deduceLiteral(pat, p.Kind, p.Value, v)
	case *ast.RecordPat:
		return r.deduceRecordPat(env, p, termMap, labelNames, v)
	case *ast.TuplePat:
		terms := make([]unify.Term, len(p.Args))
		for i, arg := range p.Args {
			vArg := r.u.Variable()
			err := r.deducePat(env, arg, termMap, nil, vArg)
			if err != nil {
				return err
			}
			terms[i] = vArg
		}
		r.regEquiv(pat, v, r.tupleTerm(terms))
		return nil
	case *ast.WildcardPat:
		r.reg(pat, v)
		return nil
	default:
		return &Error{
			Span: pat.Span(),
			Msg: "cannot deduce type for pattern " +
				pat.Op().String(),
		}
	}
}

func bindAll(env typeEnv, termMap []patTerm) typeEnv {
	for _, pt := range termMap {
		switch pt.kind {
		case ptOver:
			env = &overTypeEnv{parent: env, name: pt.name}
		case ptInst:
			//nolint:forcetypeassert // an instance term is a variable
			env = &instTypeEnv{
				parent: env, name: pt.name, v: pt.term.(*unify.Var),
			}
		default:
			env = bind(env, pt.name, pt.term)
		}
	}
	return env
}

// bindDeclGeneralized binds the names of a "let" declaration into
// the environment, generalizing value bindings so that they can be
// used polymorphically in the body (Hindley-Milner
// let-polymorphism), as at top level.
//
// Generalization works at the term level: it solves the constraints
// so far, finds which of a binding's type variables are local (not
// reachable from any variable that existed before the declaration),
// and binds a scheme that, on each use, copies the binding's
// (resolved) type term with fresh variables for those local
// variables. Non-value bindings (the value restriction) and
// overload instances stay monomorphic, exactly as before.
func (r *typeResolver) bindDeclGeneralized(env typeEnv,
	termMap []patTerm, priorVars []*unify.Var, decl ast.Decl,
) typeEnv {
	valueNames := generalizableNames(decl)
	if len(valueNames) == 0 {
		return bindAll(env, termMap)
	}

	// Solve the constraints accumulated so far. Actions affect only
	// this local solve (they append to a throwaway work list), so it
	// is side-effect free. If the partial program is not yet solvable,
	// fall back to binding monomorphically.
	subst, err := r.u.Unify(r.pairs, r.actions, r.constraints)
	if err != nil {
		return bindAll(env, termMap)
	}

	// The type variables free in the enclosing environment: everything
	// reachable by resolving a variable that existed before this
	// declaration. A binding variable is generalizable only if it is
	// not one of these.
	envVars := map[*unify.Var]bool{}
	for _, pv := range priorVars {
		for _, v := range termVars(subst.Resolve(pv)) {
			envVars[v] = true
		}
	}
	// As in Standard ML, a type variable of an overloaded built-in
	// operator (such as the "num" of "-") is not generalized. Its type
	// comes from how the binding is used, or, failing that, from the
	// operator's default.
	for _, p := range r.preferred {
		for _, v := range termVars(subst.Resolve(p.v)) {
			envVars[v] = true
		}
	}

	env2 := env
	for _, pt := range termMap {
		switch pt.kind {
		case ptOver:
			env2 = &overTypeEnv{parent: env2, name: pt.name}
			continue
		case ptInst:
			//nolint:forcetypeassert // an instance term is a variable
			env2 = &instTypeEnv{
				parent: env2, name: pt.name, v: pt.term.(*unify.Var),
			}
			continue
		default:
			// ptVal: an ordinary binding; fall through to the
			// generalization logic below.
		}
		if !valueNames[pt.name] {
			env2 = bind(env2, pt.name, pt.term)
			continue
		}
		resolved := subst.Resolve(pt.term)
		bindingVars := termVars(resolved)
		if r.overlapsAction(bindingVars, subst) {
			// The binding's type is determined in part by a
			// field-resolution action (a flex record whose fields come
			// from how it is used). Generalizing creates fresh variables
			// that would not carry the action, so bind it monomorphically.
			env2 = bind(env2, pt.name, pt.term)
			continue
		}
		var genVars []*unify.Var
		for _, bv := range bindingVars {
			if !envVars[bv] {
				genVars = append(genVars, bv)
			}
		}
		if len(genVars) == 0 {
			env2 = bind(env2, pt.name, pt.term)
			continue
		}
		// Capture the overload predicates the binding is left with: any
		// residual named constraint (its argument type never became
		// concrete) whose variables overlap this binding's generalizable
		// variables. Storing them on the scheme lets each use
		// re-instantiate them, so a let-generalized value that uses
		// overloaded names at an abstract type gets a qualified type and
		// evaluates by dictionary passing (hydromatic/morel#426).
		predicates := schemePredicates(subst, genVars)
		env2 = &schemeTypeEnv{
			parent: env2, name: pt.name,
			resolved: resolved, genVars: genVars,
			predicates: predicates,
		}
	}
	return env2
}

// schemePredicates returns the overload predicates to store on a
// generalized binding's scheme: each residual named overload constraint
// left by the binding's local solve whose (resolved) argument or result
// variables overlap the binding's generalizable variables. The terms are
// resolved once here; schemeTypeEnv.get refreshes them per use.
func schemePredicates(subst *unify.Substitution,
	genVars []*unify.Var,
) []schemePredicate {
	if len(subst.Residuals) == 0 {
		return nil
	}
	genSet := make(map[*unify.Var]bool, len(genVars))
	for _, g := range genVars {
		genSet[g] = true
	}
	var predicates []schemePredicate
	for _, con := range subst.Residuals {
		argTerm := subst.Resolve(con.Arg)
		resultTerm := subst.Resolve(con.Result)
		conVars := map[*unify.Var]bool{}
		collectVars(argTerm, conVars)
		collectVars(resultTerm, conVars)
		if disjointVars(conVars, genSet) {
			continue
		}
		candidates := make([]schemeCandidate, len(con.ArgResults))
		for i, ar := range con.ArgResults {
			candidates[i] = schemeCandidate{
				arg:    subst.Resolve(ar.Left),
				result: subst.Resolve(ar.Right),
			}
		}
		predicates = append(predicates, schemePredicate{
			name:       con.Name,
			arg:        argTerm,
			result:     resultTerm,
			candidates: candidates,
		})
	}
	return predicates
}

// overlapsAction reports whether any of bindingVars is the target of
// a pending field-resolution action (a flex record whose fields are
// supplied later). A binding whose type depends on such an action
// cannot be generalized by copying its term, because the copy's
// fresh variables would not carry the action.
func (r *typeResolver) overlapsAction(bindingVars []*unify.Var,
	subst *unify.Substitution,
) bool {
	if len(r.actions) == 0 {
		return false
	}
	bindSet := map[*unify.Var]bool{}
	for _, v := range bindingVars {
		bindSet[v] = true
	}
	for _, a := range r.actions {
		for _, av := range termVars(subst.Resolve(a.Var)) {
			if bindSet[av] {
				return true
			}
		}
	}
	return false
}

// generalizableNames returns the names bound by decl that may be
// generalized: names bound (by an IdPat) to a syntactic value, in a
// non-instance value declaration. The value restriction (only
// generalizing syntactic values) keeps generalization sound.
// Recursive ("fun") bindings may be generalized: within the
// definition the name is monomorphic (recursion is not
// polymorphic), but it is generalized for use in the body. A
// binding whose value contains a query is left monomorphic.
func generalizableNames(decl ast.Decl) map[string]bool {
	names := map[string]bool{}
	vd, ok := decl.(*ast.ValDecl)
	if !ok || vd.Inst {
		return names
	}
	for _, b := range vd.Binds {
		idPat, ok := b.Pat.(*ast.IDPat)
		if ok && isValueExp(b.Exp) && !containsQuery(b.Exp) {
			names[idPat.Name] = true
		}
	}
	return names
}

// isValueExp reports whether an expression is a syntactic value: a
// function, a variable, or a constant.
func isValueExp(exp ast.Expr) bool {
	switch exp.(type) {
	case *ast.Fn, *ast.ID, *ast.Literal:
		return true
	default:
		return false
	}
}

// containsQuery reports whether an expression contains a relational
// query ("from", "exists", "forall"). Such an expression is left
// un-generalized.
func containsQuery(exp ast.Expr) bool {
	// lint: sort until '^\t}' where '^\tcase '
	switch e := exp.(type) {
	case *ast.AnnotatedExp:
		return containsQuery(e.Exp)
	case *ast.Apply:
		return containsQuery(e.Fn) || containsQuery(e.Arg)
	case *ast.AttributedExp:
		return containsQuery(e.Exp)
	case *ast.Case:
		return containsQuery(e.Exp) || anyMatchQuery(e.Matches)
	case *ast.Fn:
		return anyMatchQuery(e.Matches)
	case *ast.From:
		return true
	case *ast.If:
		return containsQuery(e.Cond) || containsQuery(e.IfTrue) ||
			containsQuery(e.IfFalse)
	case *ast.InfixCall:
		return containsQuery(e.A0) || containsQuery(e.A1)
	case *ast.Let:
		return letContainsQuery(e)
	case *ast.ListExp:
		return anyExpQuery(e.Args)
	case *ast.PrefixCall:
		return containsQuery(e.A)
	case *ast.Raise:
		return containsQuery(e.E)
	case *ast.RangeList:
		return rangeListContainsQuery(e)
	case *ast.Record:
		return recordContainsQuery(e)
	case *ast.Tuple:
		return anyExpQuery(e.Args)
	case *ast.TypeStringExp:
		return containsQuery(e.Exp)
	}
	return false
}

func letContainsQuery(e *ast.Let) bool {
	if containsQuery(e.Exp) {
		return true
	}
	for _, d := range e.Decls {
		vd, ok := d.(*ast.ValDecl)
		if !ok {
			continue
		}
		if slices.ContainsFunc(vd.Binds, func(b *ast.ValBind) bool {
			return containsQuery(b.Exp)
		}) {
			return true
		}
	}
	return false
}

func rangeListContainsQuery(e *ast.RangeList) bool {
	return slices.ContainsFunc(e.Items, func(it ast.RangeItem) bool {
		return it.Lo != nil && containsQuery(it.Lo) ||
			it.Hi != nil && containsQuery(it.Hi)
	})
}

func recordContainsQuery(e *ast.Record) bool {
	if e.Base != nil && containsQuery(e.Base) {
		return true
	}
	if slices.ContainsFunc(e.Fields, func(f ast.Field) bool {
		return containsQuery(f.Exp)
	}) {
		return true
	}
	found := false
	for _, m := range e.Modifiers {
		m.ForEachExp(func(x ast.Expr) {
			found = found || containsQuery(x)
		})
	}
	return found
}

func anyExpQuery(exps []ast.Expr) bool {
	return slices.ContainsFunc(exps, containsQuery)
}

func anyMatchQuery(matches []*ast.Match) bool {
	return slices.ContainsFunc(matches, func(m *ast.Match) bool {
		return containsQuery(m.Exp)
	})
}

func (r *typeResolver) deduceExp(env typeEnv, exp ast.Expr,
	v *unify.Var,
) error {
	// lint: sort until '^\t}' where '^\tcase '
	switch e := exp.(type) {
	case *ast.AnnotatedExp:
		term, err := r.astTypeTerm(env, e.Type)
		if err != nil {
			return err
		}
		r.equiv(v, term)
		err = r.deduceExp(env, e.Exp, v)
		if err != nil {
			return err
		}
		r.regAnnotated(exp, term)
		return nil
	case *ast.Apply:
		return r.deduceApply(env, e, v)
	case *ast.AttributedExp:
		return r.deduceAttributed(env, e, v)
	case *ast.Case:
		return r.deduceCase(env, e, v)
	case *ast.Cast:
		return r.deduceCast(env, e, v)
	case *ast.CheckExp:
		return r.deduceCheckExp(env, e, v)
	case *ast.Elements:
		return r.deduceElements(e, v)
	case *ast.Fn:
		vResult := r.u.Variable()
		for _, m := range e.Matches {
			err := r.deduceMatch(env, m, v, vResult)
			if err != nil {
				return err
			}
		}
		r.reg(exp, v)
		return nil
	case *ast.From:
		return r.deduceFrom(env, e, v)
	case *ast.ID:
		return r.deduceID(env, e, v)
	case *ast.If:
		return r.deduceIf(env, e, v)
	case *ast.InfixCall:
		return r.deduceInfix(env, e, v)
	case *ast.Let:
		env2 := env
		for i, d := range e.Decls {
			var termMap []patTerm
			// Snapshot the variables that exist before this
			// declaration; a variable the declaration introduces that
			// is not reachable from one of these is local to the
			// binding, and can be generalized (let-polymorphism).
			priorVars := r.u.Variables()
			d2, err := r.deduceDecl(env2, d, &termMap)
			if err != nil {
				return err
			}
			e.Decls[i] = d2
			env2 = r.bindDeclGeneralized(env2, termMap, priorVars, d2)
		}
		err := r.deduceExp(env2, e.Exp, v)
		if err != nil {
			return err
		}
		r.reg(exp, v)
		return nil
	case *ast.ListExp:
		vElem := r.u.Variable()
		for _, arg := range e.Args {
			err := r.deduceExp(env, arg, vElem)
			if err != nil {
				return err
			}
		}
		r.regEquiv(exp, v, r.listTerm(r.elemTerm(e.Args, vElem)))
		return nil
	case *ast.Literal:
		return r.deduceLiteral(exp, e.Kind, e.Value, v)
	case *ast.PrefixCall:
		return r.deduceOpCall(env, opNegate, e,
			[]ast.Expr{e.A}, v)
	case *ast.Raise:
		return r.deduceRaise(env, e, v)
	case *ast.RangeList:
		return r.deduceRangeList(env, e, v)
	case *ast.Record:
		return r.deduceRecord(env, e, v)
	case *ast.RecordSelector:
		return &Error{
			Span: e.Span(),
			Msg: "unresolved flex record (can't tell what " +
				"fields there are besides #" + e.Name + ")",
		}
	case *ast.Tuple:
		terms := make([]unify.Term, len(e.Args))
		for i, arg := range e.Args {
			vArg := r.u.Variable()
			err := r.deduceExp(env, arg, vArg)
			if err != nil {
				return err
			}
			terms[i] = vArg
		}
		r.regEquiv(exp, v, r.tupleTerm(terms))
		return nil
	case *ast.TypeStringExp:
		// "type_string e" is a string; its operand is typed so that
		// the resolver can render the operand's type.
		vOperand := r.u.Variable()
		err := r.deduceExp(env, e.Exp, vOperand)
		if err != nil {
			return err
		}
		r.regEquiv(exp, v, r.primTerm(stringName))
		return nil
	default:
		return &Error{
			Span: exp.Span(),
			Msg: "cannot deduce type for " +
				exp.Op().String(),
		}
	}
}

// deduceID types a variable reference. A datatype constructor is
// usable as a value even if nothing bound it (e.g. it was
// declared by an earlier statement's datatype declaration).
func (r *typeResolver) deduceID(env typeEnv, id *ast.ID,
	v *unify.Var,
) error {
	// A query step binds "current" and "ordinal" under reserved
	// names, so that a quoted occurrence -- an ordinary identifier,
	// naming a field, say -- does not reach them.
	name := id.Name
	if id.Keyword {
		name = keywordName(id.Name)
	}
	term, ok := env.get(r, name)
	if ok && !shadowsBasis(env, name) {
		// A statistical aggregate, "avg" say, unless the program has
		// bound the name; its use registers the overload constraint.
		if t, isStat := r.statTerm(name); isStat {
			term = t
		}
	}
	if ok && id.Keyword && id.Name == ordinalName &&
		r.stepOrd != nil {
		// "ordinal" is positional, so it is only valid in an ordered
		// step. The step's orderedness is not yet resolved, so defer
		// the check until unification has run.
		r.ordinalUses = append(r.ordinalUses,
			ordinalUse{ord: r.stepOrd, span: id.Span()})
	}
	if !ok {
		tc, isCon := r.sys.LookupTyCon(id.Name)
		if !isCon {
			if id.Keyword {
				return &Error{
					Span: id.Span(),
					Msg: "'" + id.Name +
						"' is only valid in a query",
				}
			}
			return &Error{
				Span: id.Span(),
				Msg: "unbound variable or constructor: " +
					id.Name,
			}
		}
		conType := tc.Result
		if tc.Arg != nil {
			conType = r.sys.Fn(tc.Arg, tc.Result)
		}
		term = r.typeTerm(conType, map[int]*unify.Var{})
	}
	// An operator used as a bare value ("op +", or passed to a
	// fold) is never applied here, so nothing forces its numeric
	// type variable; register its preferred default (int for "+",
	// real for "/") so an otherwise-undetermined "op +" prints as
	// "int * int -> int".
	if b, isBuiltin := topBuiltins[id.Name]; isBuiltin &&
		b.preferred != "" {
		for _, pv := range termVars(term) {
			r.preferred = append(r.preferred,
				preferredType{v: pv, prim: b.preferred})
		}
	}
	r.regEquiv(id, v, term)
	return nil
}

// termVars returns the distinct variables in a term, in the order
// they first appear.
func termVars(t unify.Term) []*unify.Var {
	var out []*unify.Var
	seen := map[*unify.Var]bool{}
	var walk func(unify.Term)
	walk = func(t unify.Term) {
		switch t := t.(type) {
		case *unify.Var:
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		case *unify.Sequence:
			for _, s := range t.Terms {
				walk(s)
			}
		}
	}
	walk(t)
	return out
}

// deduceLiteral handles literal expressions and literal patterns,
// whose types depend only on the literal kind.
func (r *typeResolver) deduceLiteral(node ast.Node, kind ast.Op,
	value string, v *unify.Var,
) error {
	var name string
	// lint: sort until '^\t}' where '^\tcase '
	switch kind {
	case ast.BoolLiteralOp:
		name = boolName
	case ast.CharLiteralOp, ast.CharLiteralPatOp:
		err := checkCharLiteral(node, value)
		if err != nil {
			return err
		}
		name = charName
	case ast.IntLiteralOp, ast.IntLiteralPatOp:
		err := checkIntRange(node, value)
		if err != nil {
			return err
		}
		name = intName
	case ast.RealLiteralOp, ast.RealLiteralPatOp:
		name = realName
	case ast.StringLiteralOp, ast.StringLiteralPatOp:
		name = stringName
	case ast.UnitLiteralOp:
		name = "unit"
	case ast.WordLiteralOp, ast.WordLiteralPatOp:
		err := checkWordRange(node, value)
		if err != nil {
			return err
		}
		name = "word"
	default:
		return &Error{
			Span: node.Span(),
			Msg: "cannot deduce type for literal " +
				kind.String(),
		}
	}
	r.regEquiv(node, v, r.primTerm(name))
	return nil
}

// checkCharLiteral rejects a character constant that does not
// contain exactly one character. The parser stores the constant's
// unquoted content (empty for #"", "ab" for #"ab"); a valid
// constant is exactly one character. The message is Standard ML's
// wording. The check runs here, at type resolution, so an invalid
// constant is reported as a positioned error before core building
// would try to read its first rune, whether the constant is used
// as an expression or a pattern.
func checkCharLiteral(node ast.Node, value string) error {
	if _, ok := charValue(value); !ok {
		return &Error{
			Span: node.Span(),
			Msg:  "character constant not length one",
		}
	}
	return nil
}

// checkWordRange rejects a word literal that does not fit in an
// unsigned 64-bit integer, saying so the way an int literal that
// is too large does.
func checkWordRange(node ast.Node, value string) error {
	text := value[2:] // after "0w"
	base := 10
	if len(text) > 0 && (text[0] == 'x' || text[0] == 'X') {
		text, base = text[1:], 16
	}
	_, err := strconv.ParseUint(text, base, 64)
	if err != nil {
		return &Error{
			Span: node.Span(),
			Msg: "literal '" + value +
				"' is too large for type word",
		}
	}
	return nil
}

// checkIntRange rejects an int literal that does not fit in a
// signed 32-bit integer.
func checkIntRange(node ast.Node, value string) error {
	text := strings.ReplaceAll(value, "~", "-")
	_, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return &Error{
			Span: node.Span(),
			Msg: "literal '" + value +
				"' is too large for type " + intName,
		}
	}
	return nil
}

func (r *typeResolver) deduceApply(env typeEnv, apply *ast.Apply,
	v *unify.Var,
) error {
	exp, isMethod, err := r.methodApply(env, apply)
	if err != nil {
		return err
	}
	if !isMethod {
		exp, isMethod, err = r.memberOverloadApply(env, apply)
		if err != nil {
			return err
		}
	}
	if isMethod {
		// "receiver.method arg", where only inference knows the
		// receiver's type. This pass does not rewrite the tree, so
		// record the structure call and let the core resolver follow
		// it. The receiver is elaborated once, as part of that call.
		r.methodCalls[apply] = exp
		err := r.deduceExp(env, exp, v)
		if err != nil {
			return err
		}
		r.reg(apply, v)
		return nil
	}
	if id, ok := apply.Fn.(*ast.ID); ok {
		if weakeningOps[id.Name] {
			// An operator overloaded at its operand's own type
			// computes a value that type has not been shown to
			// contain, so it drops the condition of a checked type
			// whatever it was applied to.
			r.u.WeakenVar(v)
		}
		if insts := env.overloads(id.Name); insts != nil {
			return r.deduceOverloadApply(env, apply, insts, v)
		}
		if _, isNumeric := numericOpDomain[id.Name]; isNumeric {
			r.numericCalls = append(r.numericCalls,
				numericCall{
					name: id.Name, apply: apply,
					section: strings.HasPrefix(id.Name, "op ") &&
						apply != r.opCallApply,
				})
		}
	}
	vFn := r.u.Variable()
	vArg := r.u.Variable()
	r.equiv(vFn, r.fnTerm(vArg, v))
	if sel, ok := apply.Arg.(*ast.RecordSelector); ok {
		// "apply" is "f #field": "#field" has type "vArg" and
		// also "vRec -> vField"; when vRec resolves we can
		// deduce vField.
		vRec := r.u.Variable()
		vField := r.u.Variable()
		r.selectorAction(sel, vRec, vField)
		r.regEquiv(apply.Arg, vArg, r.fnTerm(vRec, vField))
	} else {
		err := r.deduceExp(env, apply.Arg, vArg)
		if err != nil {
			return err
		}
	}
	if sel, ok := apply.Fn.(*ast.RecordSelector); ok {
		r.deduceSelectorApply(env, apply, sel, vArg, v)
	} else {
		err := r.deduceExp(env, apply.Fn, vFn)
		if err != nil {
			return err
		}
	}
	if id, ok := apply.Fn.(*ast.ID); ok {
		if b, isBuiltin := topBuiltins[id.Name]; isBuiltin &&
			b.preferred != "" {
			r.preferred = append(r.preferred,
				preferredType{v: v, prim: b.preferred})
		}
	}
	r.reg(apply, v)
	return nil
}

// safeSelectorAction registers an action for a safe selector
// "arg?.field": when the receiver's type resolves, peel its
// functor layers, project the field, and re-wrap.
func (r *typeResolver) safeSelectorAction(sel *ast.RecordSelector,
	vArg, vResult *unify.Var,
) {
	fieldName := sel.Name
	r.pendingSafe = append(r.pendingSafe, pendingSafeCall{
		name: fieldName, vArg: vArg, vResult: vResult,
	})
	r.actions = append(r.actions, unify.VarAction{
		Var: vArg,
		Action: func(_ *unify.Var, t unify.Term,
			s *unify.Substitution, add func(l, r unify.Term),
		) {
			if res := safeFieldTerm(t, fieldName, s); res != nil {
				add(s.Resolve(vResult), res)
			}
		},
	})
}

// selectorAction registers an action for the record selector
// "#field": when the record type vArg becomes known, the
// selector's result type vResult is the field's type.
func (r *typeResolver) selectorAction(sel *ast.RecordSelector,
	vArg, vResult *unify.Var,
) {
	fieldName := sel.Name
	r.actions = append(r.actions, unify.VarAction{
		Var: vArg,
		Action: func(_ *unify.Var, t unify.Term,
			s *unify.Substitution, add func(l, r unify.Term),
		) {
			if fieldType := lookupField(t, fieldName, s); fieldType != nil {
				add(s.Resolve(vResult), fieldType)
			}
		},
	})
}

// deduceAttributed types an attributed expression. An attribute
// is inert, so the expression has the type of the expression it
// decorates.
func (r *typeResolver) deduceAttributed(env typeEnv,
	e *ast.AttributedExp, v *unify.Var,
) error {
	err := r.deduceExp(env, e.Exp, v)
	if err != nil {
		return err
	}
	r.reg(e, v)
	return nil
}

// deduceRangeList types a range list: every bound unifies to one
// element type, and the result is a list of it.
func (r *typeResolver) deduceRangeList(env typeEnv,
	e *ast.RangeList, v *unify.Var,
) error {
	vElem := r.u.Variable()
	for _, item := range e.Items {
		for _, bound := range []ast.Expr{item.Lo, item.Hi} {
			if bound == nil {
				continue
			}
			err := r.deduceExp(env, bound, vElem)
			if err != nil {
				return err
			}
		}
	}
	r.regEquiv(e, v, r.listTerm(vElem))
	return nil
}

// deduceRecordFields types the fields of a record expression or
// of an assign modifier, returning them sorted by label with
// their deduced terms.
func (r *typeResolver) deduceRecordFields(env typeEnv,
	recordFields []ast.Field,
) ([]labelTerm, error) {
	fields := make([]labelTerm, 0, len(recordFields))
	byLabel := map[string]ast.Expr{}
	for _, f := range recordFields {
		label := f.Label
		if label == "" {
			label = implicitLabel(f.Exp)
			if label == "" {
				return nil, &Error{
					Span: f.Exp.Span(),
					Msg:  cannotDeriveLabel + " " + ast.UnparseExpr(f.Exp),
				}
			}
		}
		if _, dup := byLabel[label]; dup {
			span := f.LabelSpan
			if span == (token.Span{}) {
				span = f.Exp.Span()
			}
			return nil, &Error{
				Span: span,
				Msg: "duplicate field '" + label +
					"' in record",
			}
		}
		byLabel[label] = f.Exp
		fields = append(fields, labelTerm{label: label})
	}
	sortFields(fields)
	for i := range fields {
		vArg := r.u.Variable()
		err := r.deduceExp(env, byLabel[fields[i].label], vArg)
		if err != nil {
			return nil, err
		}
		fields[i].term = vArg
	}
	return fields, nil
}

// deduceRecord handles a record expression, e.g. "{a=1, b=2}" or
// "{e replace a=1}".
func (r *typeResolver) deduceRecord(env typeEnv,
	record *ast.Record, v *unify.Var,
) error {
	if record.Base == nil {
		if len(record.Modifiers) > 0 {
			// The parser moves the field the modifiers apply to into
			// the base, so if there still are fields here, there was
			// not exactly one, or it had a label of its own.
			return &Error{Span: record.Span(), Msg: modifierNeedsBase}
		}
		fields, err := r.deduceRecordFields(env, record.Fields)
		if err != nil {
			return err
		}
		r.recordFields[record] = fields
		r.regEquiv(record, v, r.recordTerm(fields))
		return nil
	}
	// A record with modifiers is typed as it is written, but only
	// once we know which fields its base has. The core resolver
	// turns it into the "let"s it means.
	ops, err := r.deduceOperands(env, record)
	if err != nil {
		return err
	}
	if !ops.complete {
		return r.deduceUnresolvedRecord(env, record, v)
	}
	return r.deduceModifiedRecord(env, record, ops, v)
}

// deduceModifiedRecord types a record with modifiers, applying
// each modifier to the record the one before it produced.
//
// The record is typed as it is written. Nothing is desugared here:
// the core resolver builds the "let"s the modifiers mean, once the
// types are settled. Desugaring first would lose the type of the
// record being modified, because a destructuring pattern meets its
// alias with a record term, which head-reduces.
//
// Each modifier sees the fields of the record it is applied to,
// which shadow the enclosing environment, so that
// "{r replace i = j, j = i}" means what it looks like; and the
// assignments of one modifier are simultaneous, because each reads
// the fields as they were before that modifier. An operand — the
// base, or the argument of an "all" modifier — is outside every
// modifier, and sees no fields at all.
func (r *typeResolver) deduceModifiedRecord(env typeEnv,
	record *ast.Record, ops *operands, v *unify.Var,
) error {
	fields := r.fieldVariables(ops, record.Base)
	// A chain of modifiers claims the type of the record it
	// modifies only if every one of them leaves its shape alone.
	shapeKept := true
	// A modifier that changes the shape cannot claim the type, but
	// the type's own conditions need not be lost with the name.
	checks := r.baseChecks(ops, record.Base)
	for _, m := range record.Modifiers {
		var allFields []labelVar
		if all, ok := m.(*ast.AllModifier); ok {
			allFields = r.fieldVariables(ops, all.Exp)
		}
		sources, err := applyModifier(m, labelsOf(fields),
			labelsOf(allFields))
		if err != nil {
			return err
		}
		shapeKept = shapeKept && preserves(sources, labelsOf(fields))
		checks = inheritChecks(checks, sources)
		// The fields of the record this modifier is applied to shadow
		// the enclosing environment; only an assignment has
		// expressions, and only they can refer to them.
		env2 := env
		for _, f := range fields {
			env2 = bind(env2, f.label, f.v)
		}
		next := make([]labelVar, len(sources))
		for i, src := range sources {
			var fieldV *unify.Var
			fieldV, err = r.sourceVar(env2, src, fields, allFields)
			if err != nil {
				return err
			}
			next[i] = labelVar{label: src.label, v: fieldV}
		}
		sortLabelVars(next)
		err = r.deduceSkippedExps(env2, m, sources)
		if err != nil {
			return err
		}
		fields = next
	}
	terms := make([]labelTerm, len(fields))
	for i, f := range fields {
		terms[i] = labelTerm{label: f.label, term: f.v}
	}
	r.recordFields[record] = terms
	if shapeKept {
		// The shape is the base's, so the type is too, conditions
		// and name included; a record assembled from the fields
		// would be a plain record, and would have lost them.
		r.equiv(v, ops.vars[record.Base])
		r.reg(record, v)
		return nil
	}
	recordTerm := r.recordTerm(terms)
	if len(checks) == 0 {
		r.regEquiv(record, v, recordTerm)
		return nil
	}
	// The conditions were written for the record the modifiers were
	// applied to, so they are typed again here, against the record
	// they produced. The result is a checked type that has no name.
	checks, err := r.typeChecks(env, "", record.Span(), recordTerm,
		checks)
	if err != nil {
		return err
	}
	desc := termDesc(recordTerm) + ast.UnparseChecks(checks)
	r.regEquiv(record, v,
		r.aliasTerm(desc, "", checks, recordTerm))
	return nil
}

// desugarExp replaces each postfix method call in an expression
// by the call it desugars to.
//
// A rebuilt node takes the type of the node it replaces, because
// nothing types it afterwards: morel-java rewrites as it types,
// and every node it makes is typed as it is made. A form this does
// not know is left alone, which claims less and is safe.
func (r *typeResolver) desugarExp(e ast.Expr) ast.Expr {
	if apply, isApply := e.(*ast.Apply); isApply {
		if desugared, isMethod := r.methodCalls[apply]; isMethod {
			// The call it desugars to may hold one of its own.
			return r.keepType(e, r.desugarExp(desugared))
		}
	}
	// lint: sort until '^\t}' where '^\tcase '
	switch e := e.(type) {
	case *ast.AnnotatedExp:
		exp := r.desugarExp(e.Exp)
		if exp == e.Exp {
			return e
		}
		return r.keepType(e,
			ast.NewAnnotatedExp(e.Span(), exp, e.Type))
	case *ast.Apply:
		fn, arg := r.desugarExp(e.Fn), r.desugarExp(e.Arg)
		if fn == e.Fn && arg == e.Arg {
			return e
		}
		return r.keepType(e, ast.NewApply(e.Span(), fn, arg))
	case *ast.If:
		cond := r.desugarExp(e.Cond)
		ifTrue, ifFalse := r.desugarExp(e.IfTrue), r.desugarExp(e.IfFalse)
		if cond == e.Cond && ifTrue == e.IfTrue &&
			ifFalse == e.IfFalse {
			return e
		}
		return r.keepType(e,
			ast.NewIf(e.Span(), cond, ifTrue, ifFalse))
	case *ast.InfixCall:
		a0, a1 := r.desugarExp(e.A0), r.desugarExp(e.A1)
		if a0 == e.A0 && a1 == e.A1 {
			return e
		}
		return r.keepType(e,
			ast.NewInfixCall(e.Span(), e.Kind, a0, a1))
	case *ast.ListExp:
		args, changed := r.desugarExps(e.Args)
		if !changed {
			return e
		}
		return r.keepType(e, ast.NewListExp(e.Span(), args))
	case *ast.PrefixCall:
		a := r.desugarExp(e.A)
		if a == e.A {
			return e
		}
		return r.keepType(e, ast.NewPrefixCall(e.Span(), e.Kind, a))
	case *ast.Tuple:
		args, changed := r.desugarExps(e.Args)
		if !changed {
			return e
		}
		return r.keepType(e, ast.NewTuple(e.Span(), args))
	default:
		return e
	}
}

func (r *typeResolver) desugarExps(exps []ast.Expr) ([]ast.Expr,
	bool,
) {
	out := make([]ast.Expr, len(exps))
	changed := false
	for i, e := range exps {
		out[i] = r.desugarExp(e)
		if out[i] != e {
			changed = true
		}
	}
	return out, changed
}

// keepType gives a rewritten node the type of the node it
// replaces.
func (r *typeResolver) keepType(old, exp ast.Expr) ast.Expr {
	if term, ok := r.nodeTerm[old]; ok {
		r.nodeTerm[exp] = term
	}
	return exp
}

// termDesc is how a term is written, for the description of a
// checked type that has no name.
func termDesc(t unify.Term) string {
	return t.String()
}

// baseChecks are the conditions of the type of a record modifier's
// base, if it is a checked type.
func (r *typeResolver) baseChecks(ops *operands,
	base ast.Expr,
) []*ast.Fn {
	info, ok := r.aliases[baseAliasDesc(r, ops, base)]
	if !ok {
		return nil
	}
	return info.checks
}

// baseAliasDesc is the description of the alias term a record
// modifier's base resolves to, or "" if it is not an alias.
func baseAliasDesc(r *typeResolver, ops *operands,
	base ast.Expr,
) string {
	term, ok := r.nodeTerm[base]
	if !ok {
		term = ops.vars[base]
	}
	desc, isAlias := aliasTermName(term)
	if !isAlias {
		return ""
	}
	return desc
}

// inheritChecks returns the conditions that survive a modifier,
// rewritten for the record it produced.
//
// A field the modifier kept is still there, under whatever label
// it kept it at; one it assigned to holds a value that was never
// shown to satisfy anything, and one it removed is not there at
// all. So a condition is carried over if it depends only on
// fields that were kept, and is rewritten to name them as the
// result names them.
func inheritChecks(checks []*ast.Fn,
	sources []modField,
) []*ast.Fn {
	if len(checks) == 0 {
		return nil
	}
	fields := map[string]string{}
	for _, src := range sources {
		if kept, isKept := src.src.(keptField); isKept {
			fields[kept.field] = src.label
		}
	}
	var out []*ast.Fn
	for _, c := range checks {
		if c2 := inheritCheck(c, fields); c2 != nil {
			out = append(out, c2)
		}
	}
	return out
}

// labelVar is one field of a record a modifier is applied to or
// produces: its label, and the variable that stands for its type.
type labelVar struct {
	label string
	v     *unify.Var
}

// labelsOf returns the labels of fields, in order.
func labelsOf(fields []labelVar) []string {
	if fields == nil {
		return nil
	}
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.label
	}
	return names
}

// sortLabelVars sorts fields by label, as a record type is sorted.
func sortLabelVars(fields []labelVar) {
	slices.SortFunc(fields, func(a, b labelVar) int {
		switch {
		case a.label == b.label:
			return 0
		case types.LabelLess(a.label, b.label):
			return -1
		default:
			return 1
		}
	})
}

// fieldVar returns the variable of the field with the given label.
// applyModifier names only fields it was given, so there is always
// one.
func fieldVar(fields []labelVar, label string) *unify.Var {
	for _, f := range fields {
		if f.label == label {
			return f.v
		}
	}
	panic("no field " + label)
}

// sourceVar returns the variable for the type of one field of a
// modified record, and types the expression that gives its value,
// if it has one.
//
// An assigned value is typed against the variable of the field it
// assigns to, rather than against one of its own, which is what
// makes an assignment preserve the field's type. "lenient" says
// not to, and then the field takes the value's type instead.
func (r *typeResolver) sourceVar(env typeEnv, src modField,
	fields, allFields []labelVar,
) (*unify.Var, error) {
	// lint: sort until '^\t}' where '^\tcase '
	switch source := src.src.(type) {
	case assignedField:
		fieldV := r.u.Variable()
		if source.sameType {
			fieldV = fieldVar(fields, src.label)
		}
		return fieldV, r.deduceExp(env, source.exp, fieldV)
	case keptField:
		return fieldVar(fields, source.field), nil
	case takenField:
		taken := fieldVar(allFields, source.field)
		if !source.sameType {
			return taken, nil
		}
		// The field keeps its type, and the value taken from the
		// "all" argument must have it.
		kept := fieldVar(fields, src.label)
		r.pairs = append(r.pairs,
			unify.TermPair{Left: kept, Right: taken})
		return kept, nil
	default:
		panic("unknown field source")
	}
}

// deduceSkippedExps types the expressions of a modifier that no
// field took. A verb that skips a label leaves the expression it
// was given with nothing to assign it to; it is typed all the
// same, because the user wrote it, and so that every expression in
// the tree has a type when the checks that follow unification walk
// it.
func (r *typeResolver) deduceSkippedExps(env typeEnv, m ast.Modifier,
	sources []modField,
) error {
	assign, ok := m.(*ast.AssignModifier)
	if !ok {
		return nil
	}
	used := map[ast.Expr]bool{}
	for _, src := range sources {
		if a, isAssign := src.src.(assignedField); isAssign {
			used[a.exp] = true
		}
	}
	for _, f := range assign.Fields {
		if !used[f.Exp] {
			err := r.deduceExp(env, f.Exp, r.u.Variable())
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// fieldVariables returns a variable for the type of each field of
// a record operand.
//
// The fields are read out of the operand's term by an action,
// rather than by unifying that term with a record of variables.
// Unifying would meet an alias with a plain record, and erase it,
// which is how the type of a record being modified used to be
// lost.
func (r *typeResolver) fieldVariables(ops *operands,
	exp ast.Expr,
) []labelVar {
	names := ops.names[exp]
	fields := make([]labelVar, len(names))
	for i, name := range names {
		fields[i] = labelVar{label: name, v: r.u.Variable()}
	}
	sortLabelVars(fields)
	r.actions = append(r.actions, unify.VarAction{
		Var: ops.vars[exp],
		Action: func(_ *unify.Var, t unify.Term,
			s *unify.Substitution, add func(l, r unify.Term),
		) {
			for _, f := range fields {
				if fieldType := lookupField(t, f.label, s); fieldType != nil {
					add(s.Resolve(f.v), fieldType)
				}
			}
		},
	})
	return fields
}

// deduceUnresolvedRecord types a record whose modifiers cannot be
// applied yet, because the fields of the base (or of the argument
// of an "all" modifier) are not known.
//
// It types the modifiers' expressions — in the enclosing
// environment, because without the field names there is nothing to
// shadow them — so that the checks that run after unification see
// a tree in which every expression has a type. An "all" modifier's
// argument has been typed already, as an operand. The record's own
// type is left unconstrained: if a later pass does not resolve it,
// checkRecordModifiers reports an unresolved flex record.
func (r *typeResolver) deduceUnresolvedRecord(env typeEnv,
	record *ast.Record, v *unify.Var,
) error {
	for _, m := range record.Modifiers {
		assign, ok := m.(*ast.AssignModifier)
		if !ok {
			continue
		}
		for _, f := range assign.Fields {
			err := r.deduceExp(env, f.Exp, r.u.Variable())
			if err != nil {
				return err
			}
		}
	}
	r.unresolvedRecords = append(r.unresolvedRecords, record)
	r.reg(record, v)
	return nil
}

// checkRecordModifiers checks that every record with modifiers had
// them applied. One that did not is a record whose base's fields
// never became known, for the same reason that the argument of
// "#f" must be known.
func (r *typeResolver) checkRecordModifiers() error {
	if len(r.unresolvedRecords) == 0 {
		return nil
	}
	record := r.unresolvedRecords[0]
	var labels []string
	for _, m := range record.Modifiers {
		m.ForEachLabel(func(label string) {
			labels = append(labels, label)
		})
	}
	slices.Sort(labels)
	labels = slices.Compact(labels)
	besides := ""
	if len(labels) > 0 {
		for i, label := range labels {
			labels[i] = "#" + label
		}
		besides = " besides " + strings.Join(labels, ", ")
	}
	return &Error{
		Span: record.Base.Span(),
		Msg: "unresolved flex record (can't tell what fields" +
			" there are" + besides + ")",
	}
}

// operands holds the base of a record with modifiers, and the
// argument of each of its "all" modifiers, as deduced by
// deduceOperands.
type operands struct {
	// vars gives the variable each operand's type was deduced into.
	vars map[ast.Expr]*unify.Var
	// names gives the field names of each operand whose type is a
	// known record.
	names map[ast.Expr][]string
	// complete is whether every operand's field names are known.
	complete bool
}

// deduceOperands types the operands of a record with modifiers:
// its base, and the argument of each of its "all" modifiers.
//
// Each is typed in the enclosing environment — an operand is
// outside every modifier, and so sees none of their fields — and
// its field names are looked up, because a modifier cannot be
// applied until they are known.
//
// A name that is unknown now may become known when the type of the
// expression is unified with something concrete — as when a
// lambda's parameter type is settled by a call further down the
// declaration. An action then records the names, and the
// declaration is deduced again.
func (r *typeResolver) deduceOperands(env typeEnv,
	record *ast.Record,
) (*operands, error) {
	exps := []ast.Expr{record.Base}
	for _, m := range record.Modifiers {
		if all, ok := m.(*ast.AllModifier); ok {
			exps = append(exps, all.Exp)
		}
	}
	type pending struct {
		exp ast.Expr
		v   *unify.Var
	}
	ops := &operands{
		vars:  map[ast.Expr]*unify.Var{},
		names: map[ast.Expr][]string{},
	}
	var unknown []pending
	for _, exp := range exps {
		v := r.u.Variable()
		err := r.deduceExp(env, exp, v)
		if err != nil {
			return nil, err
		}
		ops.vars[exp] = v
		if known, ok := r.fieldNames[exp]; ok {
			ops.names[exp] = known
			continue
		}
		unknown = append(unknown, pending{exp, v})
	}
	if len(unknown) > 0 {
		// Solve the constraints accumulated so far. As in
		// bindDeclGeneralized, the solve is local and side-effect
		// free, so we can run it as often as we like.
		subst, err := r.u.Unify(r.pairs, r.actions, r.constraints)
		for _, p := range unknown {
			var known []string
			if err == nil {
				known = termFieldNames(subst.Resolve(p.v))
			}
			if known != nil {
				r.fieldNames[p.exp] = known
				ops.names[p.exp] = known
				continue
			}
			r.rememberFieldsLater(p.exp, p.v)
		}
	}
	ops.complete = len(ops.names) == len(exps)
	return ops, nil
}

// rememberFieldsLater asks for the field names of an expression to
// be recorded when its type becomes known, and for the declaration
// to be deduced again, so that the record that needs them can be
// desugared.
func (r *typeResolver) rememberFieldsLater(exp ast.Expr,
	v *unify.Var,
) {
	r.actions = append(r.actions, unify.VarAction{
		Var: v,
		Action: func(_ *unify.Var, t unify.Term,
			_ *unify.Substitution, _ func(l, r unify.Term),
		) {
			names := termFieldNames(t)
			if names == nil {
				return
			}
			if _, known := r.fieldNames[exp]; !known {
				r.fieldNames[exp] = names
				r.fieldsLearned = true
			}
		},
	})
}

// termFieldNames returns the field names of a record or tuple
// term, otherwise nil.
//
// "unit" is the record with no fields — recordTerm maps "{}" onto
// it — so its field names are the empty list, not nil. Were they
// nil, "{{} extend i = 1}" would never be desugared, and would end
// as an unresolved flex record.
func termFieldNames(t unify.Term) []string {
	// A record reached through a type alias is still a record.
	seq, ok := unaliasTerm(t).(*unify.Sequence)
	if !ok {
		return nil
	}
	if seq.Op == unitName {
		return []string{}
	}
	return fieldList(seq)
}

// deduceRecordPat handles a record pattern, e.g. "{a, b = p}" or
// "{a, ...}".
func (r *typeResolver) deduceRecordPat(env typeEnv,
	pat *ast.RecordPat, termMap *[]patTerm, labelNames []string,
	v *unify.Var,
) error {
	byLabel := map[string]ast.Pat{}
	for _, f := range pat.Fields {
		byLabel[f.Label] = f.Pat
	}
	// The field set is the pattern's own labels or, in a match
	// list, the union of the labels of the sibling patterns.
	if labelNames == nil {
		for _, f := range pat.Fields {
			labelNames = append(labelNames, f.Label)
		}
	}
	fields := make([]labelTerm, len(labelNames))
	for i, label := range labelNames {
		fields[i] = labelTerm{label: label}
	}
	sortFields(fields)
	for i := range fields {
		vArg := r.u.Variable()
		if fieldPat, ok := byLabel[fields[i].label]; ok {
			err := r.deducePat(env, fieldPat, termMap, nil, vArg)
			if err != nil {
				return err
			}
		}
		fields[i].term = vArg
	}
	term := r.recordTerm(fields)
	if !pat.Ellipsis {
		r.regEquiv(pat, v, term)
		return nil
	}
	// The pattern has an ellipsis, so it matches any record with
	// at least these fields. When the source record's type
	// becomes known, unify the named fields' types.
	labelTypes := map[string]bool{}
	for _, f := range fields {
		labelTypes[f.label] = true
	}
	v2 := r.u.Variable()
	r.equiv(v2, term)
	r.actions = append(r.actions, unify.VarAction{
		Var: v,
		Action: func(_ *unify.Var, t unify.Term,
			s *unify.Substitution, add func(l, r unify.Term),
		) {
			seq, ok := t.(*unify.Sequence)
			if !ok {
				return
			}
			var fields2 []labelTerm
			for i, fieldName := range fieldList(seq) {
				if labelTypes[fieldName] {
					fields2 = append(fields2, labelTerm{
						label: fieldName,
						term:  seq.Terms[i],
					})
				}
			}
			add(s.Resolve(v2), r.recordTerm(fields2))
		},
	})
	r.reg(pat, v)
	return nil
}

// deduceInfix handles an infix operator application. The logical
// connectives type as bool directly; any other operator desugars
// to the application of its top-level binding, "a + b" becoming
// "(op +) (a, b)".
func (r *typeResolver) deduceInfix(env typeEnv, call *ast.InfixCall,
	v *unify.Var,
) error {
	switch call.Kind {
	case ast.OverOp:
		return r.deduceOver(env, call, v)
	case ast.AndalsoOp, ast.ImpliesOp, ast.OrelseOp:
		err := r.deduceExp(env, call.A0, v)
		if err != nil {
			return err
		}
		err = r.deduceExp(env, call.A1, v)
		if err != nil {
			return err
		}
		r.regEquiv(call, v, r.primTerm(boolName))
		return nil
	default:
		name, ok := infixOpNames[call.Kind]
		if !ok {
			return &Error{
				Span: call.Span(),
				Msg: "cannot deduce type for " +
					call.Kind.String(),
			}
		}
		return r.deduceOpCall(env, name, call,
			[]ast.Expr{call.A0, call.A1}, v)
	}
}

// deduceOpCall types an operator call as the application of the
// operator's top-level binding to its operands.
func (r *typeResolver) deduceOpCall(env typeEnv, name string,
	call ast.Expr, args []ast.Expr, v *unify.Var,
) error {
	span := call.Span()
	var arg ast.Expr
	if len(args) == 1 {
		arg = args[0]
	} else {
		arg = ast.NewTuple(span, args)
	}
	apply := ast.NewApply(span, ast.NewID(span, name), arg)
	r.opCallApply = apply
	err := r.deduceApply(env, apply, v)
	if err != nil {
		return err
	}
	r.reg(call, v)
	return nil
}

// deduceOverloadApply types the application of an overloaded name.
// Each instance is a function; a constraint requires the argument
// to match one instance's parameter type, and equates the result
// with that instance's result type. As unification resolves the
// argument type, candidates that cannot match are pruned; when one
// remains, the result type is fixed.
func (r *typeResolver) deduceOverloadApply(env typeEnv,
	apply *ast.Apply, insts []*unify.Var, v *unify.Var,
) error {
	vArg := r.u.Variable()
	err := r.deduceExp(env, apply.Arg, vArg)
	if err != nil {
		return err
	}
	name := ""
	if id, ok := apply.Fn.(*ast.ID); ok {
		name = id.Name
	}
	argResults := make([]unify.TermPair, len(insts))
	for i, iv := range insts {
		vP := r.u.Variable()
		vR := r.u.Variable()
		r.equiv(iv, r.fnTerm(vP, vR))
		argResults[i] = unify.TermPair{Left: vP, Right: vR}
	}
	// Name the constraint so that, if the argument type never becomes
	// concrete, it can be surfaced as a residual and become a
	// predicate of a qualified type.
	r.constraints = append(r.constraints,
		unify.OverloadNamed(name, vArg, v, argResults))
	r.reg(apply, v)
	return nil
}

func (r *typeResolver) deduceIf(env typeEnv, ifExp *ast.If,
	v *unify.Var,
) error {
	vCond := r.u.Variable()
	err := r.deduceExp(env, ifExp.Cond, vCond)
	if err != nil {
		return err
	}
	r.equiv(vCond, r.primTerm(boolName))
	err = r.deduceExp(env, ifExp.IfTrue, v)
	if err != nil {
		return err
	}
	err = r.deduceExp(env, ifExp.IfFalse, v)
	if err != nil {
		return err
	}
	r.reg(ifExp, v)
	return nil
}

// deduceCase handles "case exp of pat => exp | ...". Every rule's
// pattern unifies with the scrutinee's type. If any rule has a
// record pattern, all the rules' record patterns share the union
// of their field names, which lets a rule mention only the fields
// it needs.
func (r *typeResolver) deduceCase(env typeEnv, caseExp *ast.Case,
	v *unify.Var,
) error {
	v2 := r.u.Variable()
	err := r.deduceExp(env, caseExp.Exp, v2)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var labelNames []string
	if seq, ok := r.nodeTerm[caseExp.Exp].(*unify.Sequence); ok {
		for _, label := range fieldList(seq) {
			seen[label] = true
			labelNames = append(labelNames, label)
		}
	}
	for _, m := range caseExp.Matches {
		if recordPat, ok := m.Pat.(*ast.RecordPat); ok {
			for _, f := range recordPat.Fields {
				if !seen[f.Label] {
					seen[f.Label] = true
					labelNames = append(labelNames, f.Label)
				}
			}
		}
	}
	err = r.deduceMatchList(env, caseExp.Matches, labelNames,
		v2, v)
	if err != nil {
		return err
	}
	r.reg(caseExp, v)
	return nil
}

// deduceMatchList handles the rules of a case: each rule's
// pattern has the scrutinee's type, and each rule's expression
// has the result type.
func (r *typeResolver) deduceMatchList(env typeEnv,
	matches []*ast.Match, labelNames []string,
	argVariable, resultVariable *unify.Var,
) error {
	for _, m := range matches {
		var termMap []patTerm
		err := r.deducePat(env, m.Pat, &termMap, labelNames,
			argVariable)
		if err != nil {
			return err
		}
		env2 := bindAll(env, termMap)
		err = r.deduceExp(env2, m.Exp, resultVariable)
		if err != nil {
			return err
		}
	}
	return nil
}

// deduceMatch handles one match rule "pat => exp" of a fn: the
// rule's type is "typeof(pat) -> typeof(exp)".
func (r *typeResolver) deduceMatch(env typeEnv, match *ast.Match,
	argVariable, resultVariable *unify.Var,
) error {
	vPat := r.u.Variable()
	var termMap []patTerm
	err := r.deducePat(env, match.Pat, &termMap, nil, vPat)
	if err != nil {
		return err
	}
	// The rule's type is settled before its body is deduced, so
	// that what the function's own type says about the parameter
	// reaches the body. A postfix method call dispatches on the
	// head of its receiver's type, and a parameter whose type comes
	// only from the function's -- "(fn ds => ds.length ()) :
	// {d:int} bag -> int" -- has no other way to learn it.
	r.regEquiv(match, argVariable,
		r.fnTerm(r.patTerm(match.Pat, vPat), resultVariable))
	env2 := bindAll(env, termMap)
	return r.deduceExp(env2, match.Exp, resultVariable)
}

// patTerm is the term of a match's pattern: the variable it was
// deduced into, or the type it was annotated with, where that
// names a type alias. An annotation on a parameter declares what
// the function takes, so "fun f (x: nat) = x" is "nat -> nat"
// where the variable alone would say "int -> int".
func (r *typeResolver) patTerm(pat ast.Pat,
	vPat *unify.Var,
) unify.Term {
	if _, annotated := pat.(*ast.AnnotatedPat); !annotated {
		return vPat
	}
	term, ok := r.nodeTerm[pat]
	if !ok {
		return vPat
	}
	if _, isAlias := aliasTermName(term); !isAlias {
		return vPat
	}
	return term
}

// deduceSelectorApply types "#field arg": when vArg (the argument
// type) resolves to a record, we can deduce v. A safe selector
// ("arg?.field") instead tunnels through the receiver's functor
// layers.
func (r *typeResolver) deduceSelectorApply(env typeEnv, apply *ast.Apply,
	sel *ast.RecordSelector, vArg, v *unify.Var,
) {
	param := unify.Term(vArg)
	switch t, isStat := r.relationalStat(sel, apply.Arg, env); {
	case isStat:
		// "Relational.avg", whose type is overloaded.
		r.equiv(v, t)
	case sel.Safe:
		r.safeSelectorAction(sel, vArg, v)
	default:
		r.selectorAction(sel, vArg, v)
		param = r.fileSelectorParam(apply, sel, v, param)
	}
	r.reg2(sel, r.fnTerm(param, v))
	r.selectorCalls = append(r.selectorCalls,
		selectorCall{sel: sel, apply: apply})
}

// statTerm returns the type of a use of a statistical aggregate --
// "avg", "stddevSamp", "varPop" and so on, and their "Opt" and "Some"
// forms (hydromatic/morel#503) -- which is overloaded on its element
// type: "'e collection -> 'r", constrained so that 'e is int, real or
// decimal. The mean of int or real values is a real, and of decimal
// values a decimal; every other statistic is a real. It returns false
// for any other name.
func (r *typeResolver) statTerm(name string) (unify.Term, bool) {
	base, some := strings.CutSuffix(name, "Some")
	opt := some
	if !some {
		base, opt = strings.CutSuffix(name, "Opt")
	}
	if !slices.Contains(statNames, base) {
		return nil, false
	}
	vElem, vOrd, vResult := r.u.Variable(), r.u.Variable(), r.u.Variable()
	elem := unify.Term(vElem)
	if some {
		elem = unify.Apply(typeOption, vElem)
	}
	result := unify.Term(vResult)
	if opt {
		result = unify.Apply(typeOption, vResult)
	}
	realTerm := r.primTerm(realName)
	candidate := func(t, mean unify.Term) unify.Candidate {
		if base != avgName {
			mean = realTerm
		}
		return unify.Candidate{Term: t, Action: unify.Equiv(vResult, mean)}
	}
	decimal := unify.Apply(decimalName)
	r.constraints = append(r.constraints, unify.Constraint{
		Arg: vElem,
		Candidates: []unify.Candidate{
			candidate(r.primTerm(intName), realTerm),
			candidate(realTerm, realTerm),
			candidate(decimal, decimal),
		},
	})
	return r.fnTerm(r.collectionTerm(elem, vOrd), result), true
}

// relationalStat returns the type of "Relational.avg" and the other
// statistical aggregates of the Relational structure; see statTerm.
func (r *typeResolver) relationalStat(sel *ast.RecordSelector,
	arg ast.Expr, env typeEnv,
) (unify.Term, bool) {
	id, isID := arg.(*ast.ID)
	if !isID || id.Name != "Relational" || shadowsBasis(env, id.Name) {
		return nil, false
	}
	return r.statTerm(sel.Name)
}
