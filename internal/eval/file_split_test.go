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

//nolint:testpackage // white-box: the field splitter is unexported
package eval

import (
	"errors"
	"slices"
	"testing"
)

// TestSplitFields checks how a line of a data file splits into
// fields: a quoted field may hold a comma, a doubled quote in it is
// one quote, and an empty field is a field.
func TestSplitFields(t *testing.T) {
	tests := []struct {
		line string
		want []string
	}{
		{"a,b,c", []string{"a", "b", "c"}},
		{"'hello, world',7", []string{"'hello, world'", "7"}},
		{"'it''s',x", []string{"'it's'", "x"}},
		{"1,,NULL,", []string{"1", "", "NULL", ""}},
		{"''", []string{"''"}},
	}
	for _, tt := range tests {
		if got := splitFields(tt.line); !slices.Equal(got, tt.want) {
			t.Errorf("splitFields(%q) = %q, want %q", tt.line, got,
				tt.want)
		}
	}
}

// TestParseUnclosedQuote checks that a field that starts with a quote
// but does not end with one is not a value of its column's type, and
// raises Fail.
func TestParseUnclosedQuote(t *testing.T) {
	tests := []struct {
		typ, field, want string
	}{
		{"string", "'", "value ' in column c is not a valid string"},
		{"string", "'a, b", "value 'a, b in column c is not a valid string"},
		{"string", "'a'b", "value 'a'b in column c is not a valid string"},
		{"int", "'7", "value '7 in column c is not a valid int"},
		{"string option", "'", "value ' in column c is not a valid string"},
	}
	for _, tt := range tests {
		_, err := parserOf(tt.typ).parse("c", tt.field)
		var e *MorelError
		if !errors.As(err, &e) || e.Exn != ExnFail {
			t.Errorf("parse(%q, %q): got %v, want Fail", tt.typ, tt.field,
				err)
			continue
		}
		con, isCon := e.ExnValue.(Con)
		if !isCon || con.Arg != tt.want {
			t.Errorf("parse(%q, %q): got %v, want %q", tt.typ, tt.field,
				e.ExnValue, tt.want)
		}
	}
	// A field that is quoted whole is still a value.
	v, err := parserOf("string").parse("c", "'a, b'")
	if err != nil || v != "a, b" {
		t.Errorf("parse(string, 'a, b'): got %v, %v", v, err)
	}
}
