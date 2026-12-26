// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: pty-isolation-v1-separate-uid-default

package main

import (
	"log"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Hyper-Int/OrcaBot/sandbox/internal/pty"
)

func init() {
	log.Printf("[pty-isolation] REVISION: pty-isolation-v1-separate-uid-default loaded at %s", time.Now().Format(time.RFC3339))
}

// Audit F3: PTY children must not share the server's uid, because a same-uid
// child can read the server's /proc/<pid>/environ and files. The UID pool
// (2000-2099) already provides separate uids; this decides whether it is used.
//
// Default: use the pool. If the capability to switch uid is missing, refuse to
// spawn rather than silently running the agent as the server's own uid.
// ORCABOT_PTY_SEPARATE_UID=off is the only way to opt out (it is logged loudly).

const (
	capSetgid = 6 // CAP_SETGID, linux/capability.h
	capSetuid = 7 // CAP_SETUID
)

// isolationInput is the facts the decision needs, so it can be tested without root.
type isolationInput struct {
	OptOut     bool
	HasSetID   bool   // CAP_SETUID and CAP_SETGID are both effective
	SandboxGID uint32 // 0 means the "sandbox" group does not exist
}

type isolationPlan struct {
	UsePool bool
	Refuse  string // non-empty: refuse every PTY spawn with this reason
}

func planPTYIsolation(in isolationInput) isolationPlan {
	switch {
	case in.OptOut:
		return isolationPlan{}
	case !in.HasSetID:
		return isolationPlan{Refuse: "CAP_SETUID/CAP_SETGID not available: PTY children cannot be given a separate uid (set ORCABOT_PTY_SEPARATE_UID=off to accept the risk)"}
	case in.SandboxGID == 0:
		return isolationPlan{Refuse: "'sandbox' group not found: PTY children cannot be given a separate gid (set ORCABOT_PTY_SEPARATE_UID=off to accept the risk)"}
	}
	return isolationPlan{UsePool: true}
}

// ptySeparateUIDOptOut is true only for an explicit "off".
func ptySeparateUIDOptOut() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("ORCABOT_PTY_SEPARATE_UID")), "off")
}

// capEffContains reports whether the CapEff line of /proc/self/status has the
// capability bit set. Anything unparsable is "not held" (fail closed).
func capEffContains(status string, capBit uint) bool {
	for _, line := range strings.Split(status, "\n") {
		if !strings.HasPrefix(line, "CapEff:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return false
		}
		v, err := strconv.ParseUint(fields[1], 16, 64)
		return err == nil && v&(1<<capBit) != 0
	}
	return false
}

func hasSetIDCaps() bool {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	s := string(data)
	return capEffContains(s, capSetuid) && capEffContains(s, capSetgid)
}

// applyPTYIsolation runs after the egress block. If the egress setup already
// initialised the pool or refused spawns, it does nothing. Otherwise it applies
// the default: a separate uid per PTY through the existing pool, or refusal.
// Only Linux has uid switching; other platforms (local dev) are left alone.
func applyPTYIsolation(server *Server) {
	if runtime.GOOS != "linux" || pty.GetPool() != nil || pty.SpawnRefusal() != "" {
		return
	}
	plan := planPTYIsolation(isolationInput{
		OptOut:     ptySeparateUIDOptOut(),
		HasSetID:   hasSetIDCaps(),
		SandboxGID: pty.LookupSandboxGID(),
	})
	switch {
	case plan.Refuse != "":
		pty.RefuseSpawns(plan.Refuse)
		log.Printf("[pty-isolation] FAIL SAFE: PTY creation is refused (E79770): %s", plan.Refuse)
	case plan.UsePool:
		// Same order as setupKernelEgress: socket first, then the pool, so
		// "socket exists" always implies "pool initialised".
		if err := NewPrivilegedSocket(server).Start(); err != nil {
			reason := "privileged socket failed to start: " + err.Error()
			pty.RefuseSpawns(reason)
			log.Printf("[pty-isolation] FAIL SAFE: PTY creation is refused (E79770): %s", reason)
			return
		}
		pty.InitPool(pty.LookupSandboxGID())
		log.Printf("[pty-isolation] PTY children run under pool uids %d-%d, not the server uid", pty.PoolBaseUID, pty.PoolBaseUID+pty.PoolSize-1)
	default:
		log.Printf("[pty-isolation] WARNING: ORCABOT_PTY_SEPARATE_UID=off - PTY children share the server's uid and can read its environment and files")
	}
}
