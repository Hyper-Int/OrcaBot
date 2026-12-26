// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: env-v3-unset-broker-base-urls
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Hyper-Int/OrcaBot/sandbox/internal/broker"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/id"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/sessions"
)

func isCredentialEnvKey(key string) bool {
	key = strings.ToUpper(key)
	if strings.HasSuffix(key, "_URL") || strings.HasSuffix(key, "_BASE_URL") || strings.HasSuffix(key, "_BROKER") {
		return false
	}
	return strings.Contains(key, "KEY") || strings.Contains(key, "TOKEN") || strings.Contains(key, "SECRET") || strings.Contains(key, "PASSWORD")
}

// SecretConfig represents a secret with optional broker protection.
type SecretConfig struct {
	Value           string `json:"value"`
	BrokerProtected bool   `json:"broker_protected"` // If true, use broker instead of setting env var directly
}

// ApprovedDomainConfig represents an approved domain for a custom secret.
type ApprovedDomainConfig struct {
	SecretName   string `json:"secret_name"`
	Domain       string `json:"domain"`
	HeaderName   string `json:"header_name"`
	HeaderFormat string `json:"header_format"`
}

type envUpdateRequest struct {
	Set             map[string]string       `json:"set"`              // Regular env vars (set directly)
	Secrets         map[string]SecretConfig `json:"secrets"`          // Secrets with broker protection option
	ApprovedDomains []ApprovedDomainConfig  `json:"approved_domains"` // Pre-approved domains for custom secrets
	Unset           []string                `json:"unset"`
	ApplyNow        bool                    `json:"apply_now"`
}

type envUpdateResponse struct {
	Status string `json:"status"`
}

var envNamePattern = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

const envRevision = "env-v3-unset-broker-base-urls"

func init() {
	log.Printf("[env] REVISION: %s loaded at %s", envRevision, time.Now().Format(time.RFC3339))
}

func (s *Server) handleSessionEnv(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	var req envUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "E79744: Invalid JSON body", http.StatusBadRequest)
		return
	}

	// An approvals-only update is valid: it replaces the session's approvals.
	if len(req.Set) == 0 && len(req.Secrets) == 0 && len(req.Unset) == 0 && req.ApprovedDomains == nil {
		http.Error(w, "E79745: No environment variables provided", http.StatusBadRequest)
		return
	}

	// Validate env var names
	for key := range req.Set {
		if !envNamePattern.MatchString(key) {
			http.Error(w, "E79746: Invalid environment variable name", http.StatusBadRequest)
			return
		}
	}
	for key := range req.Secrets {
		if !envNamePattern.MatchString(key) {
			http.Error(w, "E79746: Invalid environment variable name", http.StatusBadRequest)
			return
		}
	}
	for _, key := range req.Unset {
		if !envNamePattern.MatchString(key) {
			http.Error(w, "E79746: Invalid environment variable name", http.StatusBadRequest)
			return
		}
	}

	// Process secrets - configure broker and build effective env vars
	effectiveEnvVars := make(map[string]string)
	secretValues := make(map[string]string) // For redaction

	// Copy regular env vars
	for key, value := range req.Set {
		if isCredentialEnvKey(key) {
			http.Error(w, "E79749: credential values must use the brokered secrets field", http.StatusBadRequest)
			return
		}
		effectiveEnvVars[key] = value
	}
	for _, config := range req.Secrets {
		if !config.BrokerProtected {
			http.Error(w, "E79748: secrets must be broker-protected", http.StatusBadRequest)
			return
		}
	}

	// Process secrets with broker protection
	brokerPort := session.BrokerPort()
	sessionBroker := session.Broker()

	// Only clear and rebuild broker configs when secrets are provided.
	// This preserves configs when only updating plain env vars.
	// Use session-scoped clear to avoid clobbering other sessions' configs.
	if len(req.Secrets) > 0 {
		sessionBroker.ClearConfigsForSession(session.ID)
	} else if len(req.Unset) > 0 {
		// Remove configs for secrets being unset — session-scoped keys prevent
		// one session from removing another's broker configs.
		for _, name := range req.Unset {
			sessionBroker.RemoveConfigForSession(broker.ConfigKey(session.ID, "custom/"+name), session.ID)
			// Remove every provider config that consumes this env key.
			// REVISION: env-v2-multi-provider-per-key
			for siblingName := range broker.GetAllProvidersByEnvKey(name) {
				sessionBroker.RemoveConfigForSession(broker.ConfigKey(session.ID, siblingName), session.ID)
			}
		}
	}

	for secretName, config := range req.Secrets {
		// Only brokered secrets should be redacted
		secretValues[secretName] = config.Value

		// Broker-protected: the broker holds the credential; PTY-facing env gets only a URL.
		providerName, providerSpec := broker.GetProviderByEnvKey(secretName)

		if providerSpec != nil {
			// Built-in provider: use hardcoded config
			// Broker URL includes session ID for config isolation
			if providerSpec.BrokerEnvKey == "" {
				http.Error(w, "E79750: provider broker URL is not configured", http.StatusBadRequest)
				return
			}
			// Use 127.0.0.1 because the local broker listens on IPv4.
			effectiveEnvVars[providerSpec.BrokerEnvKey] = fmt.Sprintf("http://127.0.0.1:%d/broker/%s/%s",
				brokerPort, session.ID, providerName)

			// Install configs for every provider that consumes this env key. Most
			// keys map 1:1, but some (e.g. OPENROUTER_API_KEY) drive both an
			// OpenAI-compatible and an Anthropic-compatible broker entry.
			// REVISION: env-v2-multi-provider-per-key
			for siblingName, siblingSpec := range broker.GetAllProvidersByEnvKey(secretName) {
				sessionBroker.SetConfig(broker.ConfigKey(session.ID, siblingName), &broker.ProviderConfig{
					Name:          siblingName,
					TargetBaseURL: siblingSpec.TargetBaseURL,
					HeaderName:    siblingSpec.HeaderName,
					HeaderFormat:  siblingSpec.HeaderFormat,
					SecretValue:   config.Value,
					SessionID:     session.ID,
				})
			}
		} else {
			// Custom secret: use dynamic domain approval
			// Broker URL includes session ID for config isolation
			customID := "custom/" + secretName
			// Local broker URL is kept separate from credential key names.
			effectiveEnvVars[secretName+"_BROKER"] = fmt.Sprintf("http://127.0.0.1:%d/broker/%s/%s",
				brokerPort, session.ID, customID)

			sessionBroker.SetConfig(broker.ConfigKey(session.ID, customID), &broker.ProviderConfig{
				Name:        customID,
				SecretValue: config.Value,
				SessionID:   session.ID,
				// TargetBaseURL, HeaderName, HeaderFormat are dynamic for custom secrets
			})
		}
	}

	// Update session's secret values for output redaction
	session.SetSecrets(secretValues)

	// Only update approved domains if explicitly provided in the request
	// nil means "don't change", empty array means "clear all"
	// Use session-scoped clear to avoid revoking other sessions' approvals.
	if req.ApprovedDomains != nil {
		sessionBroker.ClearApprovedDomainsForSession(session.ID)
		for _, approval := range req.ApprovedDomains {
			sessionBroker.AddApprovedDomain(session.ID, approval.SecretName, approval.Domain, &broker.ApprovedDomainConfig{
				Domain:       approval.Domain,
				HeaderName:   approval.HeaderName,
				HeaderFormat: approval.HeaderFormat,
				SessionID:    session.ID,
			})
		}
	}

	// Write to .env file
	root := session.Workspace().Root()
	if err := updateDotEnv(filepath.Join(root, ".env"), effectiveEnvVars, withBrokerEnvKeys(req.Unset, effectiveEnvVars)); err != nil {
		http.Error(w, "E79747: Failed to update .env", http.StatusInternalServerError)
		return
	}

	// REVISION: env-live-injection-v2-disable-runtime-apply
	// Runtime PTY env injection causes command bytes to leak into foreground TUIs.
	// Always apply via .env + next PTY start.
	if req.ApplyNow {
		fmt.Fprintf(os.Stderr, "[env] REVISION: env-live-injection-v2-disable-runtime-apply session=%s apply_now=true ignored\n", session.ID)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(envUpdateResponse{Status: "ok"})
}

// withBrokerEnvKeys adds, for each unset built-in key, the base-URL variable
// that pointed its harness at the broker (e.g. ANTHROPIC_BASE_URL). Left
// behind, new PTYs would send requests to a broker route that no longer
// exists. A base URL this same request sets (another secret, or the user's own
// env var) is kept.
func withBrokerEnvKeys(unset []string, set map[string]string) []string {
	out := append([]string(nil), unset...)
	seen := map[string]bool{}
	for _, name := range unset {
		seen[name] = true
	}
	for _, name := range unset {
		for _, spec := range broker.GetAllProvidersByEnvKey(name) {
			key := spec.BrokerEnvKey
			if key == "" || seen[key] {
				continue
			}
			if _, kept := set[key]; kept {
				continue
			}
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

// envQuote wraps a value in double quotes for .env file, escaping special chars.
func envQuote(value string) string {
	// Escape backslashes, double quotes, dollar signs, and backticks
	escaped := strings.ReplaceAll(value, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, `$`, `\$`)
	escaped = strings.ReplaceAll(escaped, "`", "\\`")
	return `"` + escaped + `"`
}

// envLine formats a key=value pair for .env file with export prefix
func envLine(key, value string) string {
	return "export " + key + "=" + envQuote(value)
}

func updateDotEnv(path string, set map[string]string, unset []string) error {
	for key := range set {
		if isCredentialEnvKey(key) {
			return fmt.Errorf("credential environment key %q is not allowed", key)
		}
	}
	existingLines := []string{}
	content, err := os.ReadFile(path)
	if err == nil {
		existingLines = strings.Split(string(content), "\n")
	}

	unsetSet := map[string]struct{}{}
	for _, key := range unset {
		unsetSet[key] = struct{}{}
	}

	seen := map[string]struct{}{}
	updated := make([]string, 0, len(existingLines)+len(set))

	for _, line := range existingLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			updated = append(updated, line)
			continue
		}
		// Strip "export " prefix if present for parsing
		lineToParse := trimmed
		if strings.HasPrefix(lineToParse, "export ") {
			lineToParse = strings.TrimPrefix(lineToParse, "export ")
		}
		key, _, ok := strings.Cut(lineToParse, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			updated = append(updated, line)
			continue
		}
		if _, remove := unsetSet[key]; remove {
			continue
		}
		if isCredentialEnvKey(key) {
			continue
		}
		if value, ok := set[key]; ok {
			updated = append(updated, envLine(key, value))
			seen[key] = struct{}{}
			continue
		}
		updated = append(updated, line)
		seen[key] = struct{}{}
	}

	for key, value := range set {
		if _, ok := seen[key]; ok {
			continue
		}
		updated = append(updated, envLine(key, value))
	}

	contentOut := strings.TrimRight(strings.Join(updated, "\n"), "\n") + "\n"
	return os.WriteFile(path, []byte(contentOut), 0644)
}

func applyEnvToPTYs(session *sessions.Session, set map[string]string, unset []string) error {
	for key := range set {
		if isCredentialEnvKey(key) {
			return fmt.Errorf("credential environment key %q is not allowed", key)
		}
	}
	if len(set) == 0 && len(unset) == 0 {
		return nil
	}

	marker, err := id.New()
	if err != nil {
		return err
	}
	markerToken := "__orcabot_env_" + marker + "__"

	var builder strings.Builder
	builder.WriteString(" stty -echo; set +o history 2>/dev/null; ")
	for key, value := range set {
		builder.WriteString("export ")
		builder.WriteString(key)
		builder.WriteString("=")
		builder.WriteString(shellQuote(value))
		builder.WriteString("; ")
	}
	for _, key := range unset {
		builder.WriteString("unset ")
		builder.WriteString(key)
		builder.WriteString("; ")
	}
	// Emit a marker so clients can suppress noisy output.
	builder.WriteString("history -d $((HISTCMD-1)) 2>/dev/null; set -o history 2>/dev/null; stty echo; printf '")
	builder.WriteString(markerToken)
	builder.WriteString("\\n'; \n")
	command := builder.String()

	ptys := session.ListPTYs()
	for _, info := range ptys {
		info.Hub.SuppressOutputUntil(markerToken)
		info.Hub.WriteAgentSilent([]byte(command))
	}
	return nil
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'\'"\'"\'`) + "'"
}
