// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: secretbroker-v1-peercred

//go:build linux

package secretbroker

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
)

// LoadPolicy reads {"<uid>": ["<name>", ...]}. It refuses a file that others can
// write or read, an empty policy, a bad uid and any name validName rejects.
func LoadPolicy(path string) (Policy, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o027 != 0 {
		return nil, fmt.Errorf("policy %s must not be group-writable or world-accessible (mode %v)", path, fi.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw map[string][]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("policy %s: %w", path, err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("policy %s is empty", path)
	}
	out := make(Policy, len(raw))
	for k, names := range raw {
		uid, err := strconv.Atoi(k)
		if err != nil || uid < 0 {
			return nil, fmt.Errorf("policy %s: bad uid %q", path, k)
		}
		for _, n := range names {
			if !validName.MatchString(n) {
				return nil, fmt.Errorf("policy %s: bad credential name %q", path, n)
			}
		}
		out[uid] = names
	}
	return out, nil
}
