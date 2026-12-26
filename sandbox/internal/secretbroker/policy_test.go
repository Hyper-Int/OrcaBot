// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

//go:build linux

package secretbroker

import (
	"os"
	"path/filepath"
	"testing"
)

func writePolicy(t *testing.T, body string) string {
	p := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadPolicyParses(t *testing.T) {
	pol, err := LoadPolicy(writePolicy(t, `{"992":["cliproxy-api-key"],"0":["a","b"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !pol.allows(992, "cliproxy-api-key") || pol.allows(992, "a") || !pol.allows(0, "b") {
		t.Fatalf("bad policy: %v", pol)
	}
}

func TestLoadPolicyRejectsBadInput(t *testing.T) {
	for name, body := range map[string]string{
		"not json":     `nope`,
		"bad uid":      `{"abc":["x"]}`,
		"negative uid": `{"-1":["x"]}`,
		"traversal":    `{"1":["../etc/passwd"]}`,
		"empty name":   `{"1":[""]}`,
		"empty policy": `{}`,
	} {
		if _, err := LoadPolicy(writePolicy(t, body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoadPolicyRefusesWorldReadable(t *testing.T) {
	p := writePolicy(t, `{"1":["x"]}`)
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPolicy(p); err == nil {
		t.Fatal("world-readable policy accepted")
	}
}
