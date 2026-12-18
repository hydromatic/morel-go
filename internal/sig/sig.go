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

// Package sig reads the subset of the built-in library's
// signature files (lib/*.sig) that gives the types of built-in
// values. Implementations are not needed to deduce types.
package sig

import (
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hydromatic/morel-go/internal/compile"
	"github.com/hydromatic/morel-go/internal/eval"
	"github.com/hydromatic/morel-go/internal/parse"
	"github.com/hydromatic/morel-go/internal/types"
)

// Result is what loading the signature files produced: the
// bindings, and the value specifications that could not be
// loaded yet (e.g. their types mention a structure's type, such
// as "StringCvt.radix").
type Result struct {
	Bindings []compile.Binding
	Methods  []compile.MethodInfo
	Skipped  []string
	// Overloads are the second and later forms of a member that
	// its signature declares more than once, such as the
	// "contains" of Range on a continuous set. The first form is
	// the structure's field; a later one is reached by the type of
	// its argument.
	Overloads []compile.MethodInfo
	// Constructors maps a structure to the constructors of the
	// datatypes its signature declares, such as List's "nil". A
	// constructor is a member of its structure, as a value spec is.
	Constructors map[string][]string
}

// Load reads every signature file and registers its datatypes in
// the type system. Each structure binds as a record whose fields
// are its values, so "String.size" is a field selection; the
// General structure's values and all datatype constructors also
// bind unqualified.
func Load(sys *types.System, fsys fs.FS) (*Result, error) {
	names, err := fs.Glob(fsys, "*.sig")
	if err != nil {
		return nil, fmt.Errorf("sig: %w", err)
	}
	sort.Strings(names)
	files := make([]*file, 0, len(names))
	for _, name := range names {
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("sig: %w", err)
		}
		f, err := parseFile(name, string(data))
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	result := &Result{Constructors: map[string][]string{}}
	// Register every file's types before converting any value's
	// type, because values refer to types across files (e.g.
	// "Real.fromInt" mentions "real" and "int").
	for _, f := range files {
		err := f.declareTypes(sys)
		if err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		err := f.declareCons(sys, result)
		if err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		f.bindVals(sys, result)
	}
	return result, nil
}

// file is one parsed signature file.
type file struct {
	name      string
	structure string
	typs      []typeSpec
	vals      []valSpec
}

// typeSpec is a "datatype", "type", or "eqtype" specification.
type typeSpec struct {
	name   string
	tyVars []string
	cons   []conSpec
	// body is the right-hand side of a transparent type alias,
	// "type ('a, 'b) reader = 'b -> ('a * 'b) option"; empty for a
	// datatype or an abstract type.
	body string
}

// conSpec is one constructor of a datatype specification.
type conSpec struct {
	name string
	of   string
}

// valSpec is a "val name : type" specification.
type valSpec struct {
	name   string
	typ    string
	method bool
}

// structureName converts a file name such as "string-cvt.sig" to
// a structure name such as "StringCvt".
func structureName(fileName string) string {
	stem := strings.TrimSuffix(fileName, ".sig")
	var b strings.Builder
	for segment := range strings.SplitSeq(stem, "-") {
		// lint: sort until '^		}' where '^		case '
		switch segment {
		case "":
		case "ieee":
			b.WriteString("IEEE")
		case "pp":
			b.WriteString("PP")
		default:
			b.WriteString(strings.ToUpper(segment[:1]))
			b.WriteString(segment[1:])
		}
	}
	return b.String()
}

// declareTypes registers the file's datatypes and abstract types
// so that value types anywhere in the library can refer to them.
// A type that already exists (e.g. "bool", "unit") is not
// redeclared.
func (f *file) declareTypes(sys *types.System) error {
	for _, t := range f.typs {
		if t.body != "" && mentions(t.body, t.name) {
			// A type abbreviation is not recursive: in
			// "type exn = exn" the right side is the type of that
			// name already in scope, so the specification says only
			// that the type exists. (Registering the alias would
			// make its expansion refer to itself.)
			if sys.Lookup(t.name) == nil {
				if _, ok := sys.DatatypeArity(t.name); !ok {
					return fmt.Errorf("sig: %s: type %s refers to "+
						"itself", f.name, t.name)
				}
			}
			continue
		}
		if t.body != "" {
			// A transparent alias stands for its body, which is
			// expanded wherever the name is used.
			body, err := parse.TypeString("sig", t.body)
			if err != nil {
				return fmt.Errorf("sig: %s: type %s: %w",
					f.name, t.name, err)
			}
			sys.DeclareAlias(t.name, t.tyVars, body, nil)
			continue
		}
		if t.name == "list" || sys.Lookup(t.name) != nil {
			continue
		}
		if _, ok := sys.DatatypeArity(t.name); ok {
			continue
		}
		sys.DeclareDatatype(t.name, len(t.tyVars))
	}
	return nil
}

// declareCons registers the constructors of the file's datatypes
// and binds each as a value. The first registration of a
// constructor name wins (e.g. LESS belongs to "order", not to
// IEEEReal's "real_order").
func (f *file) declareCons(sys *types.System,
	result *Result,
) error {
	for _, t := range f.typs {
		if len(t.cons) == 0 {
			continue
		}
		result2, tyVars := conResultType(sys, t)
		for _, c := range t.cons {
			if _, exists := sys.LookupTyCon(c.name); exists {
				continue
			}
			var argType types.Type
			if c.of != "" {
				var err error
				argType, err = parseType(sys, c.of, tyVars)
				if err != nil {
					return fmt.Errorf("sig: %s: constructor %s: %w",
						f.name, c.name, err)
				}
			}
			sys.DeclareTyCon(c.name, argType, result2)
			if !isIdentifier(c.name) {
				// A constructor whose name is an operator, such as
				// "::", is written "x :: xs" or "op ::"; the bare
				// name is not a term, so it does not bind.
				continue
			}
			conType := result2
			if argType != nil {
				conType = sys.Fn(argType, result2)
			}
			result.Bindings = append(result.Bindings,
				compile.Binding{Name: c.name, Type: conType})
		}
	}
	return nil
}

// mentions reports whether a type, as written, mentions a type
// name.
func mentions(typ, name string) bool {
	return slices.Contains(strings.FieldsFunc(typ, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) &&
			r != '_' && r != '\''
	}), name)
}

// isIdentifier reports whether a name can be written as a term.
// A constructor named for an operator cannot; "true" and "nil"
// can, though a signature quotes the first because it is a
// keyword.
func isIdentifier(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return unicode.IsLetter(r)
}

// conResultType returns the type that a datatype specification's
// constructors construct, and the ordinals of its type variables.
func conResultType(sys *types.System, t typeSpec) (types.Type,
	map[string]int,
) {
	tyVars := map[string]int{}
	args := make([]types.Type, len(t.tyVars))
	for i, tv := range t.tyVars {
		tyVars[tv] = i
		args[i] = sys.Var(i)
	}
	if t.name == "list" {
		return sys.List(args[0]), tyVars
	}
	if prim := sys.Lookup(t.name); prim != nil &&
		len(t.tyVars) == 0 {
		if _, isNamed := prim.(*types.Named); !isNamed {
			return prim, tyVars
		}
	}
	return sys.Named(t.name, args...), tyVars
}

// member is a structure value with its type and the number of
// distinct type variables that type mentions.
type member struct {
	field    types.Field
	ordinals []int
}

// bindVals binds the file's structure as a record whose fields
// are its values, so that "String.size" is a field selection.
// The General
// structure's values also bind unqualified. A value whose type
// cannot be converted yet is skipped.
func (f *file) bindVals(sys *types.System, result *Result) {
	var members []member
	seen := map[string]bool{}
	for _, v := range f.vals {
		tyVars := map[string]int{}
		t, err := parseMemberType(sys, v.typ, tyVars)
		if err != nil {
			result.Skipped = append(result.Skipped,
				f.structure+"."+v.name)
			continue
		}
		if seen[v.name] {
			result.Overloads = append(result.Overloads, compile.MethodInfo{
				Structure: f.structure,
				Name:      v.name,
				Type:      t,
			})
			continue
		}
		seen[v.name] = true
		members = append(members, member{
			field:    types.Field{Label: v.name, Type: t},
			ordinals: ordinalsOf(t),
		})
		if v.method {
			result.Methods = append(result.Methods, compile.MethodInfo{
				Structure: f.structure,
				Name:      v.name,
				Type:      t,
			})
		}
		if f.structure == "General" {
			// The unqualified binding keeps the type-variable names
			// the signature declared, because that is the type
			// Sys.env reports; the record member above is renumbered
			// with its neighbours, so it is parsed separately.
			declared, err := sys.Parse(v.typ)
			if err != nil {
				declared = t
			}
			result.Bindings = append(result.Bindings,
				compile.Binding{Name: v.name, Type: declared})
		}
	}
	for _, t := range f.typs {
		if t.name == "exn" {
			// An exception is a constructor of "exn", but not a
			// member of the structure that declares it.
			continue
		}
		for _, c := range t.cons {
			result.Constructors[f.structure] = append(
				result.Constructors[f.structure], c.name)
			// A constructor is a field of the structure's record,
			// as "List.nil" is, only if the structure implements
			// it; morel-java's "Option.SOME" is not a field.
			if _, ok := eval.Builtins[f.structure+"."+c.name]; !ok {
				continue
			}
			tc, ok := sys.LookupTyCon(c.name)
			if !ok {
				continue
			}
			t := tc.Result
			if tc.Arg != nil {
				t = sys.Fn(tc.Arg, tc.Result)
			}
			members = append(members, member{
				field:    types.Field{Label: c.name, Type: t},
				ordinals: ordinalsOf(t),
			})
		}
	}
	if len(members) == 0 {
		return
	}
	result.Bindings = append(result.Bindings,
		compile.Binding{
			Name: f.structure,
			Type: sys.Record(renumber(sys, members)),
		})
}

// renumber alpha-renames the members' type variables into one
// left-to-right sequence over the whole record, so that a
// structure printed as a record shows contiguous variables ('a,
// 'b, ...). Each member is independently
// polymorphic, so a variable shared by two members prints under
// two different names. Members are numbered in label order — the
// order the record displays its fields.
func renumber(sys *types.System, members []member) []types.Field {
	sort.Slice(members, func(i, j int) bool {
		return types.LabelLess(members[i].field.Label,
			members[j].field.Label)
	})
	fields := make([]types.Field, len(members))
	base := 0
	for i, m := range members {
		fields[i] = m.field
		if base > 0 && len(m.ordinals) > 0 {
			// Move the member's variables into a range of its own,
			// keeping their order, so that displaying the member
			// recovers the names it was declared with.
			args := make([]types.Type, m.ordinals[len(m.ordinals)-1]+1)
			for j := range args {
				args[j] = sys.Var(j)
			}
			for j, o := range m.ordinals {
				args[o] = sys.Var(base + j)
			}
			fields[i].Type = sys.Substitute(m.field.Type, args)
		}
		base += len(m.ordinals)
	}
	return fields
}

func parseType(sys *types.System, src string,
	tyVars map[string]int,
) (types.Type, error) {
	t, err := parse.TypeString("sig", src)
	if err != nil {
		return nil, err
	}
	return sys.FromAST(t, tyVars)
}

// parseMemberType is parseType for a structure's member, which
// keeps the type-variable names the signature declared; see
// System.FromASTNamed.
func parseMemberType(sys *types.System, src string,
	tyVars map[string]int,
) (types.Type, error) {
	t, err := parse.TypeString("sig", src)
	if err != nil {
		return nil, err
	}
	return sys.FromASTNamed(t, tyVars)
}

// ordinalsOf is the distinct type-variable ordinals of a type, in
// order. A member's are no longer 0, 1, ... n-1 -- a member
// declared with 'b and 'c alone has 1 and 2 -- so renumber reads
// them rather than assuming.
func ordinalsOf(t types.Type) []int {
	seen := map[int]bool{}
	var walk func(types.Type)
	walk = func(t types.Type) {
		// lint: sort until '^		}' where '^		case '
		switch t := t.(type) {
		case *types.Collection:
			walk(t.Elem)
		case *types.Fn:
			walk(t.Param)
			walk(t.Result)
		case *types.List:
			walk(t.Elem)
		case *types.Named:
			for _, a := range t.Args {
				walk(a)
			}
		case *types.Record:
			for _, f := range t.Fields {
				walk(f.Type)
			}
		case *types.Tuple:
			for _, a := range t.Args {
				walk(a)
			}
		case *types.Var:
			seen[t.Ordinal] = true
		}
	}
	walk(t)
	out := make([]int, 0, len(seen))
	for o := range seen {
		out = append(out, o)
	}
	sort.Ints(out)
	return out
}
