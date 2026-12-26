// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: asciilint-v1-homoglyph-guard

// Package asciilint finds non-ASCII Go identifiers. A Cyrillic "е" inside a
// name looks identical to a Latin "e" in review but is a different symbol, so
// a function can silently shadow or bypass a security check (audit F12).
package asciilint

import (
	"fmt"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Finding is one non-ASCII identifier.
type Finding struct {
	Pos   token.Position
	Ident string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s: non-ASCII identifier %q", f.Pos, f.Ident)
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// ScanSource reports every non-ASCII identifier in one Go source file.
// Comments and string literals are not inspected: only names can shadow code.
func ScanSource(filename string, src []byte) []Finding {
	fset := token.NewFileSet()
	file := fset.AddFile(filename, fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)
	var out []Finding
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return out
		}
		if tok == token.IDENT && !isASCII(lit) {
			out = append(out, Finding{Pos: fset.Position(pos), Ident: lit})
		}
	}
}

// ScanTree walks root and scans every .go file, skipping vendor and hidden dirs.
func ScanTree(root string) ([]Finding, error) {
	var out []Finding
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (name == "vendor" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		out = append(out, ScanSource(path, src)...)
		return nil
	})
	return out, err
}
