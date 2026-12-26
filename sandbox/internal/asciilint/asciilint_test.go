// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

package asciilint

import "testing"

func TestScanSourceFlagsCyrillicIdentifier(t *testing.T) {
	// "е" below is U+0435 (Cyrillic), not Latin "e".
	src := []byte("package p\nfunc chеckSpawnAllowed() {}\n")
	got := ScanSource("x.go", src)
	if len(got) != 1 || got[0].Ident != "chеckSpawnAllowed" {
		t.Fatalf("want one finding, got %v", got)
	}
}

func TestScanSourceIgnoresCommentsAndStrings(t *testing.T) {
	src := []byte("package p\n// проверка\nvar s = \"привет\"\nfunc ok() {}\n")
	if got := ScanSource("x.go", src); len(got) != 0 {
		t.Fatalf("comments/strings must be ignored, got %v", got)
	}
}

// TestSandboxTreeIsASCII is the repo-wide guard: every sandbox identifier is ASCII.
func TestSandboxTreeIsASCII(t *testing.T) {
	got, err := ScanTree("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range got {
		t.Error(f)
	}
}
