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
	"math/big"
	"slices"

	"github.com/hydromatic/morel-go/internal/ast"
	"github.com/hydromatic/morel-go/internal/token"
)

// The Range structure. A "range" value is a Con of the "range"
// datatype, one of ten interval shapes; a "continuous_set" or
// "discrete_set" wraps a normalized list of non-overlapping ranges
// in a CONTINUOUS_SET or DISCRETE_SET constructor.

const (
	rangeDatatype         = "range"
	continuousSetDatatype = "continuous_set"
	discreteSetDatatype   = "discrete_set"
	continuousSetCon      = "CONTINUOUS_SET"
	discreteSetCon        = "DISCRETE_SET"
)

// The range constructor names, in declaration order (which fixes
// their ordinals).
const (
	rConAll         = "ALL"
	rConAtLeast     = "AT_LEAST"
	rConAtMost      = "AT_MOST"
	rConClosed      = "CLOSED"
	rConClosedOpen  = "CLOSED_OPEN"
	rConGreaterThan = "GREATER_THAN"
	rConLessThan    = "LESS_THAN"
	rConOpen        = "OPEN"
	rConOpenClosed  = "OPEN_CLOSED"
	rConPoint       = "POINT"
)

var rangeConNames = []string{
	rConAll, rConAtLeast, rConAtMost, rConClosed, rConClosedOpen,
	rConGreaterThan, rConLessThan, rConOpen, rConOpenClosed, rConPoint,
}

// rangeCon builds a range value, taking the ordinal from the
// constructor's position in the declaration order.
func rangeCon(name string, arg Val) Con {
	return Con{
		Datatype: rangeDatatype,
		Name:     name,
		Arg:      arg,
		Ordinal:  slices.Index(rangeConNames, name),
	}
}

func continuousSetVal(ranges []Val) Con {
	return Con{
		Datatype: continuousSetDatatype,
		Name:     continuousSetCon,
		Arg:      ranges,
	}
}

func discreteSetVal(ranges []Val) Con {
	return Con{
		Datatype: discreteSetDatatype,
		Name:     discreteSetCon,
		Arg:      ranges,
	}
}

// setRangeList returns the list of ranges wrapped in a set value.
func setRangeList(v Val) []Val {
	con, _ := v.(Con)
	return asList(con.Arg)
}

// bound is one end of an interval. If inf, it is negative or
// positive infinity (an unbounded end); otherwise val is the
// endpoint and closed says whether it is included.
type bound struct {
	val    Val
	closed bool
	inf    bool
}

// interval is a range in bound form: lo.inf means unbounded below,
// hi.inf means unbounded above.
type interval struct {
	lo, hi bound
}

var infBound = bound{inf: true}

func closedBound(v Val) bound { return bound{val: v, closed: true} }
func openBound(v Val) bound   { return bound{val: v} }

// rangeToInterval converts a range value to bound form.
func rangeToInterval(r Val) interval {
	con, _ := r.(Con)
	// lint: sort until '^	}' where '^	case '
	switch con.Name {
	case rConAll:
		return interval{infBound, infBound}
	case rConAtLeast:
		return interval{closedBound(con.Arg), infBound}
	case rConAtMost:
		return interval{infBound, closedBound(con.Arg)}
	case rConClosed:
		lo, hi := asPair(con.Arg)
		return interval{closedBound(lo), closedBound(hi)}
	case rConClosedOpen:
		lo, hi := asPair(con.Arg)
		return interval{closedBound(lo), openBound(hi)}
	case rConGreaterThan:
		return interval{openBound(con.Arg), infBound}
	case rConLessThan:
		return interval{infBound, openBound(con.Arg)}
	case rConOpen:
		lo, hi := asPair(con.Arg)
		return interval{openBound(lo), openBound(hi)}
	case rConOpenClosed:
		lo, hi := asPair(con.Arg)
		return interval{openBound(lo), closedBound(hi)}
	case rConPoint:
		return interval{closedBound(con.Arg), closedBound(con.Arg)}
	default:
		panic("unknown range constructor: " + con.Name)
	}
}

// rangeItemInterval converts a range-list item's kind and bounds to
// bound form, parallel to rangeToInterval but from the compiled
// item rather than a range value. lo and hi are the item's evaluated
// bounds, nil where absent.
func rangeItemInterval(kind ast.RangeKind, lo, hi Val) interval {
	// lint: sort until '^	}' where '^	case '
	switch kind {
	case ast.RangeAll:
		return interval{infBound, infBound}
	case ast.RangeAtLeast:
		return interval{closedBound(lo), infBound}
	case ast.RangeAtMost:
		return interval{infBound, closedBound(hi)}
	case ast.RangeClosed:
		return interval{closedBound(lo), closedBound(hi)}
	case ast.RangeClosedOpen:
		return interval{closedBound(lo), openBound(hi)}
	case ast.RangeGreaterThan:
		return interval{openBound(lo), infBound}
	case ast.RangeLessThan:
		return interval{infBound, openBound(hi)}
	case ast.RangeOpen:
		return interval{openBound(lo), openBound(hi)}
	case ast.RangeOpenClosed:
		return interval{openBound(lo), closedBound(hi)}
	case ast.RangePoint:
		return interval{closedBound(lo), closedBound(lo)}
	default:
		panic("unknown range kind")
	}
}

// intervalToRange converts a bound-form interval back to the
// tightest range constructor.
func intervalToRange(iv interval) Val {
	switch {
	case iv.lo.inf && iv.hi.inf:
		return rangeCon(rConAll, nil)
	case iv.lo.inf:
		if iv.hi.closed {
			return rangeCon(rConAtMost, iv.hi.val)
		}
		return rangeCon(rConLessThan, iv.hi.val)
	case iv.hi.inf:
		if iv.lo.closed {
			return rangeCon(rConAtLeast, iv.lo.val)
		}
		return rangeCon(rConGreaterThan, iv.lo.val)
	}
	pair := []Val{iv.lo.val, iv.hi.val}
	switch {
	case iv.lo.closed && iv.hi.closed:
		if valsEqual(iv.lo.val, iv.hi.val) {
			return rangeCon(rConPoint, iv.lo.val)
		}
		return rangeCon(rConClosed, pair)
	case iv.lo.closed:
		return rangeCon(rConClosedOpen, pair)
	case iv.hi.closed:
		return rangeCon(rConOpenClosed, pair)
	default:
		return rangeCon(rConOpen, pair)
	}
}

func b2i(x bool) int {
	if x {
		return 1
	}
	return 0
}

// cmpBool orders two booleans with false before true.
func cmpBool(a, b bool) int { return b2i(a) - b2i(b) }

// cmpLower orders two lower bounds: unbounded is least, and for
// equal values a closed (inclusive) bound comes before an open one.
func cmpLower(a, b bound) int {
	if a.inf || b.inf {
		return cmpBool(b.inf, a.inf)
	}
	if c := compareVals(a.val, b.val); c != 0 {
		return c
	}
	return cmpBool(!a.closed, !b.closed)
}

// cmpUpper orders two upper bounds: unbounded is greatest, and for
// equal values a closed (inclusive) bound comes after an open one.
func cmpUpper(a, b bound) int {
	if a.inf || b.inf {
		return cmpBool(a.inf, b.inf)
	}
	if c := compareVals(a.val, b.val); c != 0 {
		return c
	}
	return cmpBool(a.closed, b.closed)
}

// succVal and predVal step to the next or previous discrete value.
// They succeed for the discrete types: int and char (both int32),
// and bool (false < true, with no value beyond either end).
func succVal(v Val) (Val, bool) {
	switch n := v.(type) {
	case int32:
		return n + 1, true
	case bool:
		if !n {
			return true, true
		}
	}
	return nil, false
}

// isDiscrete reports whether a value has a successor, so a range
// over it can be enumerated: int and char (int32) and bool. Real,
// string, and word are not discrete.
func isDiscrete(v Val) bool {
	switch v.(type) {
	case bool, int32:
		return true
	default:
		return false
	}
}

func predVal(v Val) (Val, bool) {
	switch n := v.(type) {
	case int32:
		return n - 1, true
	case bool:
		if n {
			return false, true
		}
	}
	return nil, false
}

// firstVal is the least value included by a finite lower bound.
// An open bound excludes its own value, so the least included one
// is the next in the element type's domain -- which is a step the
// type must make: a bound open on a tuple has no successor that
// the value alone can give.
func firstVal(lo bound, d *Discrete) Val {
	if lo.closed {
		return lo.val
	}
	v, _ := stepUp(lo.val, d)
	return v
}

// lastVal is the greatest value included by a finite upper bound.
func lastVal(hi bound, d *Discrete) Val {
	if hi.closed {
		return hi.val
	}
	v, _ := stepDown(hi.val, d)
	return v
}

// emptyInterval reports an interval that contains no values, such
// as CLOSED (5, 3) or OPEN (3, 3).
func emptyInterval(iv interval) bool {
	if iv.lo.inf || iv.hi.inf {
		return false
	}
	c := compareVals(iv.lo.val, iv.hi.val)
	if c > 0 {
		return true
	}
	if c == 0 {
		return !iv.lo.closed || !iv.hi.closed
	}
	return false
}

// connected reports whether interval b, which sorts at or after a,
// overlaps or touches a, so the two should merge. When discrete is
// set, intervals with no discrete value between them also merge.
func connected(a, b interval, discrete bool) bool {
	if a.hi.inf || b.lo.inf {
		return true
	}
	c := compareVals(a.hi.val, b.lo.val)
	if c > 0 {
		return true
	}
	if c == 0 {
		return a.hi.closed || b.lo.closed
	}
	if !discrete {
		return false
	}
	last, first := lastVal(a.hi, nil), firstVal(b.lo, nil)
	if last == nil || first == nil {
		return false
	}
	s, ok := succVal(last)
	return ok && compareVals(s, first) >= 0
}

// normalizeRanges sorts and merges a list of ranges into a minimal
// list of disjoint ranges. Empty ranges are dropped.
func normalizeRanges(ranges []Val, discrete bool) []Val {
	ivs := make([]interval, 0, len(ranges))
	for _, r := range ranges {
		if iv := rangeToInterval(r); !emptyInterval(iv) {
			ivs = append(ivs, iv)
		}
	}
	slices.SortStableFunc(ivs, func(a, b interval) int {
		if c := cmpLower(a.lo, b.lo); c != 0 {
			return c
		}
		return cmpUpper(a.hi, b.hi)
	})
	out := make([]interval, 0, len(ivs))
	for _, iv := range ivs {
		if n := len(out); n > 0 && connected(out[n-1], iv, discrete) {
			if cmpUpper(iv.hi, out[n-1].hi) > 0 {
				out[n-1].hi = iv.hi
			}
			continue
		}
		out = append(out, iv)
	}
	result := make([]Val, len(out))
	for i, iv := range out {
		result[i] = intervalToRange(iv)
	}
	return result
}

// flipBound turns a bound into the complement bound at the same
// value: an included endpoint becomes excluded, and vice versa.
func flipBound(b bound) bound {
	return bound{val: b.val, closed: !b.closed}
}

// complementIntervals returns the complement of a normalized list
// of disjoint intervals, on the whole ordered line.
func complementIntervals(ivs []interval) []interval {
	out := make([]interval, 0, len(ivs)+1)
	prev := infBound
	for i, iv := range ivs {
		lo := prev
		if i > 0 {
			lo = flipBound(prev)
		}
		if !iv.lo.inf {
			out = append(out, interval{lo, flipBound(iv.lo)})
		}
		prev = iv.hi
	}
	switch {
	case len(ivs) == 0:
		out = append(out, interval{infBound, infBound})
	case !prev.inf:
		out = append(out, interval{flipBound(prev), infBound})
	}
	return out
}

// intervalContains reports whether x lies in the interval.
func intervalContains(iv interval, x Val) bool {
	if !iv.lo.inf {
		c := compareVals(x, iv.lo.val)
		if c < 0 || (c == 0 && !iv.lo.closed) {
			return false
		}
	}
	if !iv.hi.inf {
		c := compareVals(x, iv.hi.val)
		if c > 0 || (c == 0 && !iv.hi.closed) {
			return false
		}
	}
	return true
}

// enumerateInterval lists the discrete values in a bounded
// interval, in ascending order. A single-valued interval needs no
// successor, so a point of any type enumerates.
func enumerateInterval(iv interval, d *Discrete) ([]Val, error) {
	first, last, err := intervalEnds(iv, d)
	if err != nil {
		return nil, err
	}
	if first == nil || last == nil {
		return nil, &MorelError{Exn: ExnDomain}
	}
	if compareVals(first, last) > 0 {
		return []Val{}, nil
	}
	err = checkRangeLength(first, last, d)
	if err != nil {
		return nil, err
	}
	if d != nil && d.Bounded() {
		// The domain numbers the values, so the ones between the
		// endpoints are read off by position rather than stepped to.
		return valuesBetween(first, last, d), nil
	}
	out := []Val{first}
	for cur := first; compareVals(cur, last) != 0; {
		s, ok := stepUp(cur, d)
		if !ok {
			return nil, &MorelError{Exn: ExnDomain}
		}
		cur = s
		out = append(out, cur)
		if len(out) > 1 && big.NewInt(int64(len(out))).
			Cmp(RangeMaxLength()) > 0 {
			// An uncounted domain -- a product with an unbounded
			// component, say -- cannot say in advance how many values
			// lie between the endpoints, so the walk is what finds
			// out that there are too many.
			return nil, &MorelError{Exn: ExnSize}
		}
	}
	return out, nil
}

// stepUp is the successor of a value: the element type's, where
// the type is known, and otherwise the one that a value alone can
// give, which serves int, char and bool.
func stepUp(v Val, d *Discrete) (Val, bool) {
	if d != nil {
		return d.Succ(v)
	}
	return succVal(v)
}

// valuesBetween lists the values from first to last inclusive, by
// their positions in the domain.
func valuesBetween(first, last Val, d *Discrete) []Val {
	lo, hi := d.Ordinal(first), d.Ordinal(last)
	out := []Val{}
	for n := new(big.Int).Set(lo); n.Cmp(hi) <= 0; n.Add(n,
		big.NewInt(1)) {
		out = append(out, d.valueAt(new(big.Int).Set(n)))
	}
	return out
}

// intervalEnds are the least and greatest values an interval
// includes. An endpoint left unbounded is the end of the element
// type's domain; where the domain has no such end -- an int
// reaches no last value -- there is nothing to enumerate towards,
// which is Size rather than a walk that never finishes.
func intervalEnds(iv interval, d *Discrete) (Val, Val, error) {
	var first, last Val
	switch {
	case !iv.lo.inf:
		first = firstVal(iv.lo, d)
	default:
		v, ok := domainEnd(d, false)
		if !ok {
			return nil, nil, &MorelError{Exn: ExnSize}
		}
		first = v
	}
	switch {
	case !iv.hi.inf:
		last = lastVal(iv.hi, d)
	default:
		v, ok := domainEnd(d, true)
		if !ok {
			return nil, nil, &MorelError{Exn: ExnSize}
		}
		last = v
	}
	return first, last, nil
}

// domainEnd is the value an unbounded endpoint stands for: the
// last value of the element type's domain, or its first.
func domainEnd(d *Discrete, top bool) (Val, bool) {
	if d == nil {
		return nil, false
	}
	if top {
		return d.Greatest()
	}
	return d.Least()
}

// checkRangeLength refuses a range with more values than the
// "rangeMaxLength" property allows. The values are counted, as
// the difference of the endpoints' positions in the domain, so a
// range of billions is refused as quickly as a range of three is
// built.
func checkRangeLength(first, last Val, d *Discrete) error {
	if d == nil || !d.Counted() {
		return nil
	}
	n := new(big.Int).Sub(d.Ordinal(last), d.Ordinal(first))
	n.Add(n, big.NewInt(1))
	if n.Cmp(RangeMaxLength()) > 0 {
		return &MorelError{Exn: ExnSize}
	}
	return nil
}

// enumerateRanges concatenates the enumerated values of each range,
// in input order.
func enumerateRanges(ranges []Val, d *Discrete) (Val, error) {
	out := []Val{}
	for _, r := range ranges {
		vs, err := enumerateInterval(rangeToInterval(r), d)
		if err != nil {
			return nil, err
		}
		out = append(out, vs...)
	}
	return out, nil
}

// rangeContainsFn is "Range.contains r x": whether x lies in r.
var rangeContainsFn = Curry2(func(r, x Val) (Val, error) {
	return intervalContains(rangeToInterval(r), x), nil
})

// rangeContinuousSetOfFn is "Range.continuousSetOf": normalize a
// list of ranges into a continuous set, merging overlapping ranges.
func rangeContinuousSetOfFn(arg Val) (Val, error) {
	return continuousSetVal(normalizeRanges(asList(arg), false)), nil
}

// rangeDiscreteSetOfFn is "Range.discreteSetOf": as continuousSetOf,
// but also merging adjacent ranges.
func rangeDiscreteSetOfFn(arg Val) (Val, error) {
	return discreteSetVal(normalizeRanges(asList(arg), true)), nil
}

// rangeFlattenFn is "Range.flatten": concatenate the values of each
// range, in input order, without merging. It knows nothing of the
// element type, so an endpoint left unbounded has no end to stand
// for; RangeFlatten is the form the compiler builds where the
// type is at hand.
func rangeFlattenFn(arg Val) (Val, error) {
	return enumerateRanges(asList(arg), nil)
}

// RangeFlatten is "Range.flatten" over a known element type: an
// endpoint left unbounded is the end of that type's domain, and a
// range with more values than "rangeMaxLength" raises Size rather
// than being walked.
func RangeFlatten(d *Discrete) Fn {
	return func(arg Val) (Val, error) {
		return enumerateRanges(asList(arg), d)
	}
}

// rangeRangesFn is "Range.ranges cs": the list of ranges in a set.
func rangeRangesFn(arg Val) (Val, error) {
	return RangeRangesFn(arg)
}

// RangeRangesFn is "ranges s" on a continuous or discrete set: the
// list of the set's ranges. The kernel binds it as the discrete-set
// overload of "Range.ranges".
func RangeRangesFn(arg Val) (Val, error) {
	return setRangeList(arg), nil
}

// rangeToListFn is "Range.toList ds": the values of a discrete set,
// in ascending order. As rangeFlattenFn, it knows nothing of the
// element type; RangeToList is the form the compiler builds where
// the type is at hand.
func rangeToListFn(arg Val) (Val, error) {
	return enumerateRanges(setRangeList(arg), nil)
}

// rangeToBagFn is "Range.toBag ds": the values of a discrete set as
// a bag.
func rangeToBagFn(arg Val) (Val, error) {
	return enumerateRanges(setRangeList(arg), nil)
}

// RangeToList is "Range.toList" over a known element type, and
// serves "Range.toBag" too: the two differ in the type of what
// they return, not in the values.
func RangeToList(d *Discrete) Fn {
	return func(arg Val) (Val, error) {
		return enumerateRanges(setRangeList(arg), d)
	}
}

// rangeComplementFn is "Range.complement cs": the continuous set of
// everything not in cs.
func rangeComplementFn(arg Val) (Val, error) {
	return RangeComplementFn(arg)
}

// RangeComplementFn is "complement cs" on a continuous set. The
// kernel binds it as the continuous-set overload of
// "Range.complement".
func RangeComplementFn(arg Val) (Val, error) {
	ranges := setRangeList(arg)
	ivs := make([]interval, len(ranges))
	for i, r := range ranges {
		ivs[i] = rangeToInterval(r)
	}
	comp := complementIntervals(ivs)
	out := make([]Val, len(comp))
	for i, iv := range comp {
		out[i] = intervalToRange(iv)
	}
	return continuousSetVal(out), nil
}

// RangeDiscreteComplement is "Range.complement ds" over a known
// element type: the discrete set of everything not in ds.
//
// It is the continuous complement with each bound closed. The
// complement of a closed bound is an open one -- everything
// outside [1, 3] starts above 3 -- and over a discrete domain
// "above 3" is "4 or more", so complementing {1..3} ∪ {7..9}
// gives AT_MOST 0, CLOSED (4, 6), AT_LEAST 10 where a continuous
// set would keep the open forms. Closing the bounds is what makes
// the result normalized, so that complementing twice returns the
// set it started from.
func RangeDiscreteComplement(d *Discrete) Fn {
	return func(arg Val) (Val, error) {
		ranges := setRangeList(arg)
		ivs := make([]interval, len(ranges))
		for i, r := range ranges {
			ivs[i] = rangeToInterval(r)
		}
		comp := complementIntervals(ivs)
		out := make([]Val, 0, len(comp))
		for _, iv := range comp {
			closed, empty := closeInterval(iv, d)
			if empty {
				// Nothing lies between the bounds: the complement of
				// {3} within a domain that has no value on one side
				// of it, say.
				continue
			}
			out = append(out, intervalToRange(closed))
		}
		return discreteSetVal(out), nil
	}
}

// closeInterval moves each open bound of an interval in to the
// adjacent value, which a discrete domain has and a continuous one
// does not. It reports true if the interval turns out to hold no
// values at all: an open bound at the end of the domain has no
// value beyond it.
func closeInterval(iv interval, d *Discrete) (interval, bool) {
	if !iv.lo.inf && !iv.lo.closed {
		v, ok := stepUp(iv.lo.val, d)
		if !ok {
			return iv, true
		}
		iv.lo = closedBound(v)
	}
	if !iv.hi.inf && !iv.hi.closed {
		v, ok := stepDown(iv.hi.val, d)
		if !ok {
			return iv, true
		}
		iv.hi = closedBound(v)
	}
	return iv, emptyInterval(iv)
}

// stepDown is the predecessor of a value, as stepUp is its
// successor.
func stepDown(v Val, d *Discrete) (Val, bool) {
	if d != nil {
		return d.Pred(v)
	}
	return predVal(v)
}

// RangeSetContainsFn is "contains s x" on a continuous or
// discrete set: whether x lies in any of the set's ranges.
var RangeSetContainsFn = Curry2(func(s, x Val) (Val, error) {
	for _, r := range setRangeList(s) {
		if intervalContains(rangeToInterval(r), x) {
			return true, nil
		}
	}
	return false, nil
})

// RangeItem is a compiled range-list item; Lo and Hi are the bound
// codes, nil where the bound is absent.
type RangeItem struct {
	Kind ast.RangeKind
	Lo   Code
	Hi   Code
}

// RangeList returns code that enumerates a list from range items,
// "[1 .. 5, 10]".
func RangeList(items []RangeItem, span token.Span) Code {
	return &rangeListCode{items: items, span: span}
}

type rangeListCode struct {
	items []RangeItem
	span  token.Span
}

func (c *rangeListCode) Eval(f *Frame) (Val, error) {
	out := []Val{}
	for _, item := range c.items {
		var lo, hi Val
		if item.Lo != nil {
			v, err := item.Lo.Eval(f)
			if err != nil {
				return nil, err
			}
			lo = v
		}
		if item.Hi != nil {
			v, err := item.Hi.Eval(f)
			if err != nil {
				return nil, err
			}
			hi = v
		}
		vals, err := enumerateRangeItem(item.Kind, lo, hi)
		if err != nil {
			// An item with no end raises Size; report it at the
			// range list, which is where it was asked for.
			return nil, stampSpan(err, c.span)
		}
		out = append(out, vals...)
	}
	return out, nil
}

func (*rangeListCode) Describe() string { return "rangeList" }

// RangeMember returns code for "x elem items" (or "x notelem items"
// when negate is set): whether x lies in any of the range items,
// tested by interval containment so a continuous or unbounded range
// needs no enumeration.
func RangeMember(x Code, items []RangeItem, negate bool) Code {
	return &rangeMemberCode{x: x, items: items, negate: negate}
}

type rangeMemberCode struct {
	x      Code
	items  []RangeItem
	negate bool
}

func (c *rangeMemberCode) Eval(f *Frame) (Val, error) {
	x, err := c.x.Eval(f)
	if err != nil {
		return nil, err
	}
	found := false
	for _, item := range c.items {
		var lo, hi Val
		if item.Lo != nil {
			lo, err = item.Lo.Eval(f)
			if err != nil {
				return nil, err
			}
		}
		if item.Hi != nil {
			hi, err = item.Hi.Eval(f)
			if err != nil {
				return nil, err
			}
		}
		if intervalContains(rangeItemInterval(item.Kind, lo, hi), x) {
			found = true
			break
		}
	}
	return found != c.negate, nil
}

func (*rangeMemberCode) Describe() string { return "rangeMember" }

// enumerateRangeItem enumerates one range-list item: a point is a
// single value, a bounded interval is enumerated by successor, and
// an unbounded form raises Size (it would produce an infinite
// list).
func enumerateRangeItem(kind ast.RangeKind, lo, hi Val) ([]Val,
	error,
) {
	switch kind {
	case ast.RangePoint:
		return []Val{lo}, nil
	case ast.RangeClosed, ast.RangeClosedOpen,
		ast.RangeOpenClosed, ast.RangeOpen:
		// A bounded interval over a non-discrete element type (real
		// or string) has no successor, so it cannot be enumerated and
		// is effectively infinite -- raise Size. It is enumerated
		// below only for a discrete type.
		if !isDiscrete(lo) {
			return nil, &MorelError{Exn: ExnSize}
		}
	default:
		// ALL, AT_LEAST, AT_MOST, LESS_THAN, GREATER_THAN.
		return nil, &MorelError{Exn: ExnSize}
	}
	lowerClosed := kind == ast.RangeClosed ||
		kind == ast.RangeClosedOpen
	upperClosed := kind == ast.RangeClosed ||
		kind == ast.RangeOpenClosed
	first := lo
	if !lowerClosed {
		s, ok := succVal(lo)
		if !ok {
			return nil, nil
		}
		first = s
	}
	last := hi
	if !upperClosed {
		p, ok := predVal(hi)
		if !ok {
			return nil, nil
		}
		last = p
	}
	var out []Val
	cur := first
	for {
		c := compareVals(cur, last)
		if c > 0 {
			break
		}
		out = append(out, cur)
		if c == 0 {
			// At the last element; do not step past it, which
			// would overflow (wrap) when last is the maximum value
			// and loop forever.
			break
		}
		nxt, ok := succVal(cur)
		if !ok {
			break
		}
		cur = nxt
	}
	return out, nil
}
