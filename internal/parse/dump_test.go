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
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/hydromatic/morel-go/internal/parse"
)

// TestDumpEveryStatement parses every statement of every script and
// dumps it, as Sys.parseTree would; it fails if the dumper does not
// know a kind of node. A statement is the lines up to one that ends
// with ";", skipping expected output ("> ..."); one that does not
// parse, such as one that tests a syntax error, is skipped.
func TestDumpEveryStatement(t *testing.T) {
	const minStatements = 8000
	count := 0
	fsys := os.DirFS("../../testdata/script")
	err := fs.WalkDir(fsys, ".",
		func(path string, _ fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(path, ".smli") {
				return err
			}
			data, err := fs.ReadFile(fsys, path)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			var b strings.Builder
			for line := range strings.SplitSeq(string(data), "\n") {
				if strings.HasPrefix(line, ">") {
					continue
				}
				b.WriteString(line + "\n")
				if !strings.HasSuffix(strings.TrimSpace(line), ";") {
					continue
				}
				count += dumpStatement(t, path, b.String())
				b.Reset()
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if count < minStatements {
		t.Errorf("dumped %d statements, want at least %d", count,
			minStatements)
	}
}

// dumpStatement dumps a statement, and returns 1, or 0 if it does
// not parse.
func dumpStatement(t *testing.T, path, statement string) int {
	t.Helper()
	n, err := parse.Stmt("stdIn", statement)
	if err != nil || n == nil {
		return 0
	}
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: cannot dump %q: %v", path, statement, r)
		}
	}()
	parse.Dump(n)
	return 1
}
