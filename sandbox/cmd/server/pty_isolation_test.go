// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

package main

import "testing"

func TestPlanPTYIsolation(t *testing.T) {
	cases := []struct {
		name       string
		in         isolationInput
		wantPool   bool
		wantRefuse bool
	}{
		{"default with caps uses pool", isolationInput{HasSetID: true, SandboxGID: 1000}, true, false},
		{"missing CAP_SETUID/SETGID fails safe", isolationInput{HasSetID: false, SandboxGID: 1000}, false, true},
		{"missing sandbox group fails safe", isolationInput{HasSetID: true, SandboxGID: 0}, false, true},
		{"explicit opt-out keeps root PTYs", isolationInput{OptOut: true}, false, false},
	}
	for _, c := range cases {
		p := planPTYIsolation(c.in)
		if p.UsePool != c.wantPool || (p.Refuse != "") != c.wantRefuse {
			t.Errorf("%s: got %+v", c.name, p)
		}
	}
}

func TestOptOutOnlyForExplicitOff(t *testing.T) {
	for v, want := range map[string]bool{"": false, "on": false, "1": false, "true": false, "off": true, "OFF": true} {
		t.Setenv("ORCABOT_PTY_SEPARATE_UID", v)
		if got := ptySeparateUIDOptOut(); got != want {
			t.Errorf("%q: got %v want %v", v, got, want)
		}
	}
}

func TestCapEffContains(t *testing.T) {
	// CapEff 0xc0 = bits 6 (SETGID) and 7 (SETUID).
	status := "Name:\tx\nCapEff:\t00000000000000c0\n"
	if !capEffContains(status, capSetuid) || !capEffContains(status, capSetgid) {
		t.Error("expected SETUID and SETGID")
	}
	if capEffContains("CapEff:\t0000000000000080\n", capSetgid) {
		t.Error("SETGID must be absent")
	}
	if capEffContains("garbage", capSetuid) {
		t.Error("unparsable status must fail closed")
	}
}
