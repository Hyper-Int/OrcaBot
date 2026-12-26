// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

package secpolicy

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func repoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

// F7: no live installers, no floating tags, every base image pinned by digest.
func TestDockerfilePinned(t *testing.T) {
	forbidden := []string{"@latest", ":latest", "deb.nodesource.com", "claude.ai/install.sh | bash", "--only-upgrade"}
	lines := strings.Split(repoFile(t, "sandbox/docker/Dockerfile"), "\n")
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		// An explicit "# pin-exempt: <reason>" on the line itself or the line above is the only way out.
		exempt := strings.Contains(trim, "pin-exempt:") || (i > 0 && strings.Contains(lines[i-1], "pin-exempt:"))
		if strings.HasPrefix(trim, "#") || exempt {
			continue
		}
		for _, f := range forbidden {
			if strings.Contains(trim, f) {
				t.Errorf("Dockerfile:%d unpinned install %q: %s", i+1, f, trim)
			}
		}
		if strings.HasPrefix(trim, "FROM ") && !strings.Contains(trim, "@sha256:") {
			t.Errorf("Dockerfile:%d base image not pinned by digest: %s", i+1, trim)
		}
	}
}

// F5: public wording must not claim agents never see the raw key, because the
// Anthropic apiKeyHelper path hands it to the Claude Code process.
func TestDocsDoNotOverclaim(t *testing.T) {
	files := []string{
		"README.md",
		"frontend/src/docs/content/getting-started.ts",
		"frontend/src/docs/content/secrets.ts",
		"frontend/src/docs/content/terminals.ts",
		"frontend/src/app/(docs)/docs/page.tsx",
		"frontend/src/app/page.tsx",
	}
	bad := regexp.MustCompile(`(?i)never see (the )?raw value|never see the raw|can't exfiltrate your keys|keeps API keys invisible|only sees placeholders`)
	for _, f := range files {
		if m := bad.FindString(repoFile(t, f)); m != "" {
			t.Errorf("%s overclaims: %q", f, m)
		}
	}
}

func TestReadmeSecuritySection(t *testing.T) {
	readme := repoFile(t, "README.md")
	i := strings.Index(readme, "## Security model")
	if i < 0 {
		t.Fatal("README.md has no '## Security model' section")
	}
	section := readme[i:]
	for _, want := range []string{"LoadCredential", "SO_PEERCRED", "apiKeyHelper", "ORCABOT_PTY_SEPARATE_UID", "untrusted"} {
		if !strings.Contains(section, want) {
			t.Errorf("Security model section does not mention %q", want)
		}
	}
}

// Option A of the secrets design: credentials come from LoadCredential=, never Environment=.
func TestSystemdUnitTemplate(t *testing.T) {
	unit := repoFile(t, "sandbox/deploy/systemd/orcabot-sandbox.service")
	if !strings.Contains(unit, "LoadCredential=") {
		t.Error("unit has no LoadCredential=")
	}
	for _, must := range []string{"NoNewPrivileges=yes", "AmbientCapabilities=CAP_SETUID CAP_SETGID"} {
		if !strings.Contains(unit, must) {
			t.Errorf("unit lacks %q", must)
		}
	}
	secretEnv := regexp.MustCompile(`(?im)^\s*Environment=.*(KEY|TOKEN|SECRET|PASSWORD)`)
	if m := secretEnv.FindString(unit); m != "" {
		t.Errorf("unit puts a credential in Environment=: %q", m)
	}
}
