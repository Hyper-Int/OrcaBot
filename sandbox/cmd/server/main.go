// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: main-v53-background-processes

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/pprof"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Hyper-Int/OrcaBot/sandbox/internal/auth"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/broker"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/browser"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/cpauth"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/debug"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/drive"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/egress"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/fs"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/geminiapprove"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/pty"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/sessions"
	"github.com/Hyper-Int/OrcaBot/sandbox/internal/ws"
)

const mainRevision = "main-v53-background-processes"

// debugExecToken is a random per-boot secret guarding POST /debug/exec. Generated
// once at startup when ORCABOT_DEBUG_EXEC=1 and delivered to the host ONLY via the
// VM console (root-only device), so a non-root agent in a PTY can neither read nor
// guess it. Empty = endpoint rejects everything.
var debugExecToken string

const (
	maxFileSizeBytes    = 50 * 1024 * 1024
	maxRecursiveEntries = 100_000
	// Upper bound on a bulk workspace import body (compressed tar.gz). Big enough
	// for real project workspaces; caps memory/disk a single request can consume.
	maxWorkspaceImportBytes = 1024 * 1024 * 1024
	// Ceilings on a single import's *decompressed* payload, guarding against a
	// gzip bomb (a small compressed body that expands enormously). These are
	// independent of the compressed-body cap (maxWorkspaceImportBytes).
	maxImportDecompressedBytes = 2 * 1024 * 1024 * 1024 // 2 GiB total across all entries
	maxImportEntries           = 100_000                // total tar entries examined
)

// errImportTooLarge is returned when a decompressed import exceeds the ceilings.
var errImportTooLarge = errors.New("import exceeds decompressed size/entry limit")

// cappedReader caps the total number of bytes that can be read through it,
// returning errImportTooLarge once the limit is crossed. Wrapping the gzip
// output in this bounds decompression even for entries the extractor skips
// (tar.Reader.Next still decompresses skipped entry data), defeating gzip bombs.
type cappedReader struct {
	r     io.Reader
	n     int64
	limit int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.n > c.limit {
		return 0, errImportTooLarge
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.limit {
		return n, errImportTooLarge
	}
	return n, err
}

var errTooManyEntries = errors.New("too many files to list")

func init() {
	log.Printf("[main] REVISION: %s loaded at %s", mainRevision, time.Now().Format(time.RFC3339))
}

// handleDebugExec runs a shell command inside the sandbox and returns its
// stdout/stderr/exit code as JSON. It is the primitive behind the desktop debug
// API and the future `orcabot` CLI (`orcabot exec`).
//
// SECURITY: two gates. (1) ORCABOT_DEBUG_EXEC=1 — set only by the desktop VM init,
// never on Fly — so the endpoint is entirely absent in production. (2) a random
// per-boot token (X-Debug-Exec-Token) delivered to the host only via the root-only
// VM console, so a non-root agent in a PTY can neither read nor guess it. This
// matters because /debug/exec runs as root: where agents are non-root (the
// egress-enabled config), it would otherwise be a privilege-escalation path. The
// token is checked first thing in the handler, constant-time.
func (s *Server) handleDebugExec(w http.ResponseWriter, r *http.Request) {
	if os.Getenv("ORCABOT_DEBUG_EXEC") != "1" {
		http.Error(w, "E79113: debug exec disabled (set ORCABOT_DEBUG_EXEC=1)", http.StatusForbidden)
		return
	}
	// Auth via the random per-boot token (X-Debug-Exec-Token), NOT the internal
	// token — on desktop the internal token is a guessable dev constant. The
	// per-boot token is delivered only over the root-only VM console, so a non-root
	// agent can neither read nor guess it. Constant-time compare; empty = reject.
	if debugExecToken == "" ||
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Debug-Exec-Token")), []byte(debugExecToken)) != 1 {
		http.Error(w, "E79114: forbidden: missing or invalid X-Debug-Exec-Token", http.StatusForbidden)
		return
	}
	var req struct {
		Cmd       string `json:"cmd"`
		TimeoutMs int    `json:"timeout_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Cmd) == "" {
		http.Error(w, "E79115: bad request: need JSON {\"cmd\": \"...\"}", http.StatusBadRequest)
		return
	}
	timeout := 15 * time.Second
	if req.TimeoutMs > 0 && req.TimeoutMs <= 120000 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", req.Cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	exitCode := 0
	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"revision":  mainRevision,
		"cmd":       req.Cmd,
		"exit_code": exitCode,
		"stdout":    stdout.String(),
		"stderr":    stderr.String(),
		"timed_out": ctx.Err() == context.DeadlineExceeded,
	})
}

// initDebugExecToken mints the random per-boot secret for POST /debug/exec and
// delivers it to the host out of band, where no in-guest agent can read it.
func initDebugExecToken() {
	if os.Getenv("ORCABOT_DEBUG_EXEC") != "1" {
		return
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		log.Printf("[debug-exec] token generation failed: %v — endpoint will reject all requests", err)
		return
	}
	debugExecToken = hex.EncodeToString(b)

	// Deliver to the host via the VM console ONLY. /dev/console is root-only
	// (crw------- root), so a non-root agent in a PTY cannot read it, and the token
	// is deliberately NOT written to the agent-readable server log. The desktop host
	// captures the console (VZ_CONSOLE_DIRECT → /tmp/vz-console.log); the CLI reads
	// the token from there. Best-effort: if the console is unavailable the endpoint
	// still works, the operator just has no way to learn the token.
	if f, err := os.OpenFile("/dev/console", os.O_WRONLY, 0); err == nil {
		fmt.Fprintf(f, "[debug-exec] auth token: %s\n", debugExecToken)
		_ = f.Close()
	} else {
		log.Printf("[debug-exec] token minted but could not write to /dev/console: %v", err)
	}
}

// ensurePathFloor guarantees a usable PATH for exec.LookPath even when the
// process is started from a bare environment (e.g. the desktop VM's PID-1 init).
func ensurePathFloor() {
	const defaultPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	cur := os.Getenv("PATH")
	switch {
	case cur == "":
		os.Setenv("PATH", defaultPath)
		log.Printf("[main] PATH was empty; set floor %q", defaultPath)
	case !strings.Contains(cur, "/usr/bin"):
		os.Setenv("PATH", cur+":"+defaultPath)
		log.Printf("[main] PATH missing core dirs; appended floor")
	}
}

func main() {
	// The control plane that created this VM, not the Fly app-wide secret (see
	// cpauth.MachineControlPlaneURLEnv). First, before anything reads CONTROLPLANE_URL.
	// REVISION: main-v50-machine-controlplane-url
	cpauth.ApplyMachineControlPlaneURL()

	// Set umask 0002 so every child process — interactive shell, bash -c, or direct
	// exec — creates group-writable files by default. Shell startup files (profile.d,
	// bashrc) only run for interactive/login shells and are bypassed entirely for
	// direct exec paths. Setting it here in the parent propagates to all children
	// regardless of exec path. Combined with /workspace setgid (GID=sandbox),
	// files created by pty-000 are writable by pty-001 and vice versa.
	// REVISION: main-v20-umask-0002
	syscall.Umask(0002)

	// Defensive PATH floor. When launched by the desktop VM's minimal init (PID 1
	// with an empty environment), os.Getenv("PATH") can be empty, which makes
	// exec.LookPath fail for every child binary — the browser stack
	// (Xvfb/x11vnc/websockify/chromium), agent CLIs, git, etc. — silently. Ensure a
	// sane PATH so child exec never fails on a bare environment. No-op on Fly and
	// anywhere PATH is already set normally.
	ensurePathFloor()

	// Mint the per-boot /debug/exec token (desktop debug API / orcabot CLI).
	initDebugExecToken()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	mcpLocalPort := os.Getenv("MCP_LOCAL_PORT")
	if mcpLocalPort == "" {
		mcpLocalPort = "8081"
	}

	// Start memory monitor for leak detection
	memMonitor := debug.NewMemoryMonitor(debug.DefaultConfig())
	memMonitor.Start()

	sessionManager := sessions.NewManager()
	server := NewServer(sessionManager)

	// Surface upstream model-provider errors (OpenRouter rate limits, out-of-credits,
	// bad key) to the dashboard as a toast instead of failing silently in the harness.
	sessionManager.Broker().SetOnProviderError(server.broadcastModelProviderError)

	// Start egress proxy (HTTP forward proxy for network access control)
	egressAllowlist := egress.NewAllowlist()
	egressProxy := egress.NewEgressProxy(egress.DefaultPort, egressAllowlist)
	egressProxy.SetApprovalCallback(server.broadcastEgressApproval)
	egressProxy.SetResolutionCallback(server.broadcastEgressResolution)
	egressProxy.SetAuditCallback(server.forwardEgressAudit)
	server.egressProxy = egressProxy
	egressGlobalEnabled := strings.EqualFold(strings.TrimSpace(os.Getenv("EGRESS_PROXY_ENABLED")), "true")
	server.egressEnabled = egressGlobalEnabled
	// When egress is enabled, route all Chromium traffic through the proxy so
	// redirects, XHR, and subresource loads are subject to the same approval flow.
	// Must be set before any sessions are created. REVISION: browser-v7-proxy-server
	if egressGlobalEnabled {
		sessionManager.SetEgressProxyPort(egress.DefaultPort)
	}
	// The proxy, transparent proxy and broker run as root: they must refuse to
	// relay to loopback services pool UIDs are blocked from (MCPLocal here; the
	// browser port range is built in). REVISION: main-v46-egress-fail-closed
	if n, err := strconv.Atoi(mcpLocalPort); err == nil {
		egress.ProtectLoopbackPort(n)
	}
	if err := egressProxy.Start(); err != nil {
		_ = os.Unsetenv("ORCABOT_EGRESS_PROXY_URL")
		log.Printf("[egress-proxy] WARNING: Failed to start egress proxy: %v (PTY processes will not have HTTP_PROXY)", err)
		if egressGlobalEnabled {
			refusePTYSpawns(fmt.Sprintf("egress proxy failed to start: %v", err))
		}
	} else {
		proxyURL := "http://127.0.0.1:8083"
		if egressGlobalEnabled {
			_ = os.Setenv("ORCABOT_EGRESS_PROXY_URL", proxyURL)
			log.Printf("[egress-proxy] Started on port %d (globally enabled)", egress.DefaultPort)
		} else {
			_ = os.Unsetenv("ORCABOT_EGRESS_PROXY_URL")
			log.Printf("[egress-proxy] Started on port %d (globally DISABLED — set EGRESS_PROXY_ENABLED=true to enable)", egress.DefaultPort)
		}
		// Best effort startup hydration. For older machines without DASHBOARD_ID env,
		// handleCreateSession performs lazy hydration when dashboard_id is provided.
		if err := server.ensureEgressAllowlistLoaded(strings.TrimSpace(os.Getenv("DASHBOARD_ID"))); err != nil {
			log.Printf("[egress-proxy] Startup allowlist hydration skipped: %v", err)
		}

		// Kernel-level egress enforcement: iptables UID-range rules + transparent proxy.
		// Requires CAP_NET_ADMIN (privileged container) and EGRESS_PROXY_ENABLED=true.
		//
		// IMPORTANT: InitPool is intentionally deferred until AFTER every enforcement
		// layer is confirmed working: initializing the pool earlier would create
		// pool-UID PTYs whose traffic is not intercepted — false security.
		//
		// FAIL CLOSED: if any step fails, PTY creation is refused (E79770) rather
		// than falling back to root PTYs, which would run outside every kernel rule
		// (egress default-deny, MCPLocal and browser-port blocks). /health stays up
		// and reports the reason so the failure is diagnosable.
		// REVISION: main-v46-egress-fail-closed
		if egressGlobalEnabled && checkNetAdmin() {
			if err := setupKernelEgress(server, egressProxy, mcpLocalPort); err != nil {
				refusePTYSpawns(err.Error())
			}
		} else if egressGlobalEnabled {
			// Without CAP_NET_ADMIN no kernel layer can be installed: PTYs would
			// run as root behind HTTP_PROXY only, which any process can ignore.
			// Fail closed like every other kernel-layer failure.
			// REVISION: main-v47-no-netadmin-fail-closed
			refusePTYSpawns("CAP_NET_ADMIN not available (not a privileged container): kernel egress enforcement cannot be installed")
		}
	}

	// Default PTY separation: a separate uid per PTY even when egress control is
	// off, or refuse to spawn. REVISION: pty-isolation-v1-separate-uid-default
	applyPTYIsolation(server)

	// Free the shared memory of an x11vnc that dies uncleanly, or enough
	// browser restarts exhaust kernel.shmmni and the browser never starts
	// again. REVISION: main-v49-shm-rmid-forced
	browser.EnableOrphanShmCleanup()

	// Chromium's user (page JS, browser_evaluate) must not reach any browser
	// port: on desktop every dashboard's websockify/x11vnc/DevTools listens in
	// one VM. setupKernelEgress installs this too; it is installed here as well
	// so it holds with egress off (the threat is a hostile page, not only an
	// agent). Idempotent. REVISION: main-v47-no-netadmin-fail-closed
	if checkNetAdmin() {
		if err := installBrowserUserPortBlock(); err != nil {
			log.Printf("[pool-iptables] WARNING: browser-user port block failed: %v", err)
			if egressGlobalEnabled {
				refusePTYSpawns(fmt.Sprintf("browser-user port block failed: %v", err))
			}
		}
	} else {
		log.Printf("[pool-iptables] WARNING: CAP_NET_ADMIN not available — Chromium pages can reach other dashboards' browser ports")
	}

	httpServer := &http.Server{
		Addr:    ":" + port,
		Handler: server.Handler(),
	}

	// Localhost-only MCP server for agents - no auth required
	// Agents running inside the sandbox can connect to localhost:8081 without tokens
	mcpLocalServer := &http.Server{
		Addr:    "127.0.0.1:" + mcpLocalPort,
		Handler: server.MCPLocalHandler(),
	}

	// Channel to listen for shutdown signals
	shutdown := make(chan os.Signal, 1)
	signal.Notify(shutdown, syscall.SIGINT, syscall.SIGTERM)

	// SIGQUIT dumps goroutine stacks for debugging hangs/leaks
	debugDump := make(chan os.Signal, 1)
	signal.Notify(debugDump, syscall.SIGQUIT)
	go func() {
		for range debugDump {
			memMonitor.DumpGoroutineStacks()
		}
	}()

	// Start main server in goroutine
	go func() {
		log.Printf("Starting server on :%s", port)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Server error: %v", err)
		}
	}()

	// Start localhost-only MCP server for agents
	go func() {
		log.Printf("Starting MCP local server on 127.0.0.1:%s (no auth required)", mcpLocalPort)
		if err := mcpLocalServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("MCP local server error: %v", err)
		}
	}()

	// Wait for shutdown signal
	sig := <-shutdown
	log.Printf("Received signal %v, shutting down...", sig)

	// Dump final memory stats before shutdown
	memMonitor.DumpGoroutineStacks()

	// Create context with timeout for graceful shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Shutdown HTTP servers (stops accepting new connections)
	if err := httpServer.Shutdown(ctx); err != nil {
		log.Printf("HTTP server shutdown error: %v", err)
	}
	if err := mcpLocalServer.Shutdown(ctx); err != nil {
		log.Printf("MCP local server shutdown error: %v", err)
	}

	// Stop egress proxy (deny all pending, close listener)
	if egressProxy != nil {
		egressProxy.Stop()
		log.Println("[egress-proxy] Stopped")
	}

	// Close all sessions (kills PTYs, agents, cleans up workspaces)
	sessionManager.Shutdown()

	// Stop memory monitor
	memMonitor.Stop()

	log.Println("Server stopped")
}

type Server struct {
	sessions                   *sessions.Manager
	wsRouter                   *ws.Router
	auth                       *auth.Middleware
	machine                    string
	startedAt                  time.Time
	driveMirror                *drive.Mirror
	driveSyncMu                sync.Mutex
	driveSyncActive            map[string]bool
	mirrorSyncMu               sync.Mutex
	mirrorSyncActive           map[string]bool
	egressProxy                *egress.EgressProxy
	egressEnabled              bool // true only when EGRESS_PROXY_ENABLED=true; gates browser egress checks
	egressAllowlistMu          sync.Mutex
	egressAllowlistDashboardID string

	// Debounce for model-provider error toasts, keyed by sessionID:status.
	providerErrMu   sync.Mutex
	providerErrLast map[string]time.Time
}

func NewServer(sm *sessions.Manager) *Server {
	authMiddleware := auth.NewMiddleware()
	if !authMiddleware.IsEnabled() {
		log.Println("WARNING: neither SANDBOX_AUTH_PUBLIC_KEY nor SANDBOX_INTERNAL_TOKEN set - all requests will be rejected")
	}
	return &Server{
		sessions:         sm,
		wsRouter:         ws.NewRouter(sm),
		auth:             authMiddleware,
		machine:          sandboxMachineID(),
		startedAt:        time.Now(),
		driveMirror:      drive.NewMirrorFromEnv(),
		driveSyncActive:  make(map[string]bool),
		mirrorSyncActive: make(map[string]bool),
		providerErrLast:  make(map[string]time.Time),
	}
}

// MCPLocalHandler returns a handler for the localhost-only MCP server (127.0.0.1:8081).
// In non-pool mode: endpoints require pty_id + X-MCP-Secret proof-of-possession.
// In pool mode: all pool-protected endpoints return 503 — callers must use the Unix socket.
//
//	The Unix socket authenticates via SO_PEERCRED and calls *ForPTY methods directly.
//	iptables also blocks pool UIDs (2000-2099) from this port as defense-in-depth.
//
// REVISION: main-v28-direct-dispatch
func (s *Server) MCPLocalHandler() http.Handler {
	mux := http.NewServeMux()

	// Health check
	mux.HandleFunc("GET /health", s.handleHealth)

	// MCP endpoints — blocked in pool mode (use Unix socket instead).
	mux.HandleFunc("GET /sessions/{sessionId}/mcp/tools", s.poolModeGuard(s.requireLocalMCPAuth(s.handleMCPListTools)))
	mux.HandleFunc("POST /sessions/{sessionId}/mcp/tools/call", s.poolModeGuard(s.requireLocalMCPAuth(s.handleMCPCallTool)))
	mux.HandleFunc("GET /sessions/{sessionId}/mcp/items", s.poolModeGuard(s.requireLocalMCPAuth(s.handleMCPListItems)))

	// Browser control — blocked in pool mode (xdg-open uses Unix socket /browser).
	// Non-pool mode: requires pty_id + X-MCP-Secret to bind caller to a PTY identity.
	// REVISION: browser-v4-tcp-pty-auth
	mux.HandleFunc("POST /sessions/{sessionId}/browser/open", s.poolModeGuard(s.handleBrowserOpenLocal))

	// PTY-identity event endpoints — blocked in pool mode.
	// REVISION: main-v21-pty-event-auth
	mux.HandleFunc("POST /sessions/{sessionId}/ptys/{ptyId}/audio", s.poolModeGuard(s.requireLocalPTYAuth(s.handleAudioEvent)))
	mux.HandleFunc("POST /sessions/{sessionId}/ptys/{ptyId}/status", s.poolModeGuard(s.requireLocalPTYAuth(s.handleTtsStatusEvent)))
	mux.HandleFunc("POST /sessions/{sessionId}/ptys/{ptyId}/agent-stopped", s.poolModeGuard(s.requireLocalPTYAuth(s.handleAgentStopped)))
	// REVISION: tools-changed-v1-restart-prompt
	mux.HandleFunc("POST /sessions/{sessionId}/ptys/{ptyId}/tools-changed", s.poolModeGuard(s.requireLocalPTYAuth(s.handleToolsChanged)))
	mux.HandleFunc("GET /sessions/{sessionId}/ptys/{ptyId}/scrollback", s.poolModeGuard(s.requireLocalPTYAuth(s.handleScrollback)))

	// Agent blocks: agents this terminal is connected to by edges — blocked in pool mode
	// (the Unix socket's /agents/ serves pool PTYs). REVISION: agent-link-v1-device-client
	mux.HandleFunc("/sessions/{sessionId}/ptys/{ptyId}/agents", s.poolModeGuard(s.requireLocalPTYAuth(s.handleAgentsLocal)))
	mux.HandleFunc("/sessions/{sessionId}/ptys/{ptyId}/agents/{action}", s.poolModeGuard(s.requireLocalPTYAuth(s.handleAgentsLocal)))
	// Terminals linked to this terminal by edges (pool mode: the Unix socket's /links).
	// REVISION: terminal-links-v1
	mux.HandleFunc("/sessions/{sessionId}/ptys/{ptyId}/links", s.poolModeGuard(s.requireLocalPTYAuth(s.handleLinksLocal)))
	// Type into this PTY's own terminal (pool mode: the Unix socket's /input). REVISION: self-input-v1
	mux.HandleFunc("POST /sessions/{sessionId}/ptys/{ptyId}/input", s.poolModeGuard(s.requireLocalPTYAuth(s.handleSelfInputLocal)))
	mux.HandleFunc("GET /sessions/{sessionId}/ptys/{ptyId}/screen", s.poolModeGuard(s.requireLocalPTYAuth(s.handleOwnScreenLocal)))

	// Anthropic key — pool-guarded: in pool mode, hooks.go writes the Unix socket URL
	// (/anthropic-key on /run/orcabot/privileged.sock) into settings.local.json, so no
	// pool PTY process ever holds the TCP URL or X-Api-Key-Token. poolModeGuard returns
	// 503 here for defense-in-depth (iptables also blocks pool UIDs from this port).
	// Non-pool mode: authenticated by per-PTY X-Api-Key-Token in handleAnthropicKey.
	// REVISION: main-v30-anthropic-key-pool-guard
	mux.HandleFunc("GET /sessions/{sessionId}/ptys/{ptyId}/anthropic-key", s.poolModeGuard(s.handleAnthropicKey))

	return mux
}

// requireLocalPTYAuth wraps a handler to require X-MCP-Secret matching the
// {ptyId} URL path parameter. Used for PTY-specific event endpoints.
// Pool mode: poolModeGuard returns 503 before this runs — only non-pool callers reach here.
// Non-pool mode: the PTY process holds the secret in ORCABOT_MCP_SECRET; legitimate
// callers (hook scripts, mcp-bridge) include it as X-MCP-Secret.
// REVISION: main-v28-direct-dispatch
func (s *Server) requireLocalPTYAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("sessionId")
		session := s.getSessionOrError(w, sessionID)
		if session == nil {
			return
		}

		ptyID := r.PathValue("ptyId")
		if ptyID == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":   true,
				"message": "E79850: ptyId path parameter required",
			})
			return
		}

		mcpSecret := r.Header.Get("X-MCP-Secret")
		storedSecret := session.GetMCPSecret(ptyID)
		if storedSecret == "" || subtle.ConstantTimeCompare([]byte(mcpSecret), []byte(storedSecret)) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":   true,
				"message": "E79851: Invalid PTY authentication",
			})
			return
		}

		next(w, r)
	}
}

// requireLocalMCPAuth wraps a handler to require pty_id + X-MCP-Secret on the
// localhost MCP server. Pool mode: poolModeGuard returns 503 before this runs.
// Non-pool mode: validates per-PTY secret (proof-of-possession).
// REVISION: main-v28-direct-dispatch
func (s *Server) requireLocalMCPAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("sessionId")
		session := s.getSessionOrError(w, sessionID)
		if session == nil {
			return
		}

		ptyID := r.URL.Query().Get("pty_id")
		if ptyID == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":   true,
				"message": "E79848: pty_id query parameter required on localhost MCP server",
			})
			return
		}

		mcpSecret := r.Header.Get("X-MCP-Secret")
		storedSecret := session.GetMCPSecret(ptyID)
		if storedSecret == "" || subtle.ConstantTimeCompare([]byte(mcpSecret), []byte(storedSecret)) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":   true,
				"message": "E79849: Invalid MCP authentication",
			})
			return
		}

		next(w, r)
	}
}

// poolModeGuard returns 503 for pool-protected MCPLocal endpoints in pool mode.
// In pool mode callers must use /run/orcabot/privileged.sock (SO_PEERCRED auth).
// This blocks root processes (e.g. Chromium --no-sandbox) that bypass iptables:
// they have no per-PTY X-MCP-Secret (withheld in pool mode) and no Unix socket access.
// REVISION: main-v28-direct-dispatch
func (s *Server) poolModeGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if pty.GetPool() != nil {
			http.Error(w, "E79116: use Unix socket in pool mode", http.StatusServiceUnavailable)
			return
		}
		next(w, r)
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Health check - unauthenticated (for load balancer probes)
	mux.HandleFunc("GET /health", s.handleHealth)

	// Debug exec — desktop debug API / `orcabot` CLI primitive. Runs a shell command
	// in the sandbox and returns stdout/stderr/exit. Gated by ORCABOT_DEBUG_EXEC=1
	// (off by default; only the desktop VM's init sets it) AND a random per-boot
	// token checked inside the handler, so it is absent in production and
	// unreachable by in-guest agents. No requireMachine: desktop has no Fly machine id.
	mux.HandleFunc("POST /debug/exec", s.handleDebugExec)

	// Debug profiling - machine routing first, then auth
	mux.HandleFunc("GET /debug/pprof/", s.requireMachine(s.auth.RequireAuthFunc(pprof.Index)))
	mux.HandleFunc("GET /debug/pprof/cmdline", s.requireMachine(s.auth.RequireAuthFunc(pprof.Cmdline)))
	mux.HandleFunc("GET /debug/pprof/profile", s.requireMachine(s.auth.RequireAuthFunc(pprof.Profile)))
	mux.HandleFunc("GET /debug/pprof/symbol", s.requireMachine(s.auth.RequireAuthFunc(pprof.Symbol)))
	mux.HandleFunc("GET /debug/pprof/trace", s.requireMachine(s.auth.RequireAuthFunc(pprof.Trace)))

	// All other routes: machine routing runs first (Fly-Replay to correct machine),
	// then auth checks the token. This ordering is critical because the release machine
	// (from fly deploy) has no SANDBOX_INTERNAL_TOKEN — auth would fail before Fly-Replay
	// could redirect to the correct dynamically-provisioned machine.

	// Sessions
	mux.HandleFunc("POST /sessions", s.requireMachine(s.auth.RequireAuthFunc(s.handleCreateSession)))
	mux.HandleFunc("DELETE /sessions/{sessionId}", s.requireMachine(s.auth.RequireAuthFunc(s.handleDeleteSession)))

	// PTYs
	mux.HandleFunc("GET /sessions/{sessionId}/ptys", s.requireMachine(s.auth.RequireAuthFunc(s.handleListPTYs)))
	mux.HandleFunc("POST /sessions/{sessionId}/ptys", s.requireMachine(s.auth.RequireAuthFunc(s.handleCreatePTY)))
	mux.HandleFunc("DELETE /sessions/{sessionId}/ptys/{ptyId}", s.requireMachine(s.auth.RequireAuthFunc(s.handleDeletePTY)))
	// A terminal's leftover background processes, for the restart dialog (bgproc.go).
	// REVISION: main-v53-background-processes
	mux.HandleFunc("GET /sessions/{sessionId}/background-processes", s.requireMachine(s.auth.RequireAuthFunc(s.handleListBackgroundProcesses)))
	mux.HandleFunc("POST /sessions/{sessionId}/background-processes/stop", s.requireMachine(s.auth.RequireAuthFunc(s.handleStopBackgroundProcesses)))
	mux.HandleFunc("POST /sessions/{sessionId}/ptys/{ptyId}/write", s.requireMachine(s.auth.RequireAuthFunc(s.handleWritePty)))
	mux.HandleFunc("POST /sessions/{sessionId}/env", s.requireMachine(s.auth.RequireAuthFunc(s.handleSessionEnv)))
	mux.HandleFunc("POST /sessions/{sessionId}/auto-sleep", s.requireMachine(s.auth.RequireAuthFunc(s.handleSessionAutoSleep)))
	mux.HandleFunc("GET /sessions/{sessionId}/metrics", s.requireMachine(s.auth.RequireAuthFunc(s.handleSessionMetrics)))
	mux.HandleFunc("GET /sessions/{sessionId}/control", s.requireMachine(s.auth.RequireAuthFunc(s.handleControlWebSocket)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/start", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserStart)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/stop", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserStop)))
	mux.HandleFunc("GET /sessions/{sessionId}/browser/status", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserStatus)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/open", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserOpen)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/screenshot", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserScreenshot)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/click", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserClick)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/type", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserType)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/evaluate", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserEvaluate)))
	mux.HandleFunc("GET /sessions/{sessionId}/browser/content", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserContent)))
	mux.HandleFunc("GET /sessions/{sessionId}/browser/html", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserHTML)))
	mux.HandleFunc("GET /sessions/{sessionId}/browser/url", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserURL)))
	mux.HandleFunc("GET /sessions/{sessionId}/browser/title", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserTitle)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/wait", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserWait)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/navigate", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserNavigate)))
	mux.HandleFunc("POST /sessions/{sessionId}/browser/scroll", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserScroll)))
	mux.HandleFunc("GET /sessions/{sessionId}/browser/{path...}", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserProxy)))
	mux.HandleFunc("GET /sessions/{sessionId}/browser", s.requireMachine(s.auth.RequireAuthFunc(s.handleBrowserProxy)))

	// Mirror sync
	mux.HandleFunc("POST /sessions/{sessionId}/mirror/sync", s.requireMachine(s.auth.RequireAuthFunc(s.handleMirrorSync)))
	mux.HandleFunc("POST /sessions/{sessionId}/mirror/cleanup", s.requireMachine(s.auth.RequireAuthFunc(s.handleMirrorCleanup)))

	// WebSocket for PTYs - auth checked via token, origin validated by upgrader
	mux.HandleFunc("GET /sessions/{sessionId}/ptys/{ptyId}/ws", s.requireMachine(s.auth.RequireAuthFunc(s.wsRouter.HandleWebSocket)))

	// Agent
	mux.HandleFunc("POST /sessions/{sessionId}/agent", s.requireMachine(s.auth.RequireAuthFunc(s.handleStartAgent)))
	mux.HandleFunc("GET /sessions/{sessionId}/agent", s.requireMachine(s.auth.RequireAuthFunc(s.handleGetAgent)))
	mux.HandleFunc("POST /sessions/{sessionId}/agent/pause", s.requireMachine(s.auth.RequireAuthFunc(s.handlePauseAgent)))
	mux.HandleFunc("POST /sessions/{sessionId}/agent/resume", s.requireMachine(s.auth.RequireAuthFunc(s.handleResumeAgent)))
	mux.HandleFunc("POST /sessions/{sessionId}/agent/stop", s.requireMachine(s.auth.RequireAuthFunc(s.handleStopAgent)))
	mux.HandleFunc("GET /sessions/{sessionId}/agent/ws", s.requireMachine(s.auth.RequireAuthFunc(s.wsRouter.HandleAgentWebSocket)))

	// Agent blocks: the dashboard owner's chat with a linked outside agent (cmd/server/agentlink.go).
	// REVISION: agent-link-v1-device-client
	mux.HandleFunc("GET /sessions/{sessionId}/agent-link/chat", s.requireMachine(s.auth.RequireAuthFunc(s.handleAgentLinkChat)))
	mux.HandleFunc("POST /sessions/{sessionId}/agent-link/chat", s.requireMachine(s.auth.RequireAuthFunc(s.handleAgentLinkChat)))

	// Filesystem
	mux.HandleFunc("GET /sessions/{sessionId}/files", s.requireMachine(s.auth.RequireAuthFunc(s.handleListFiles)))
	mux.HandleFunc("GET /sessions/{sessionId}/file", s.requireMachine(s.auth.RequireAuthFunc(s.handleGetFile)))
	mux.HandleFunc("PUT /sessions/{sessionId}/file", s.requireMachine(s.auth.RequireAuthFunc(s.handlePutFile)))
	mux.HandleFunc("DELETE /sessions/{sessionId}/file", s.requireMachine(s.auth.RequireAuthFunc(s.handleDeleteFile)))
	mux.HandleFunc("GET /sessions/{sessionId}/file/stat", s.requireMachine(s.auth.RequireAuthFunc(s.handleStatFile)))
	mux.HandleFunc("POST /sessions/{sessionId}/workspace/import", s.requireMachine(s.auth.RequireAuthFunc(s.handleImportWorkspace)))
	mux.HandleFunc("POST /sessions/{sessionId}/drive/sync", s.requireMachine(s.auth.RequireAuthFunc(s.handleDriveSync)))

	// MCP proxy - allows agents to call MCP UI tools via the control plane
	// These routes proxy requests to the control plane's internal MCP endpoints
	// The sandbox automatically injects the dashboard_id from the session
	// All MCP routes are under /sessions/{sessionId}/mcp/* for consistency
	// An MCP client should set base URL to http://localhost:PORT/sessions/{sessionId}/mcp
	mux.HandleFunc("GET /sessions/{sessionId}/mcp/tools", s.requireMachine(s.auth.RequireAuthFunc(s.handleMCPListTools)))
	mux.HandleFunc("POST /sessions/{sessionId}/mcp/tools/call", s.requireMachine(s.auth.RequireAuthFunc(s.handleMCPCallTool)))
	mux.HandleFunc("GET /sessions/{sessionId}/mcp/items", s.requireMachine(s.auth.RequireAuthFunc(s.handleMCPListItems)))

	// Audio playback - broadcasts audio events to PTY WebSocket clients
	mux.HandleFunc("POST /sessions/{sessionId}/ptys/{ptyId}/audio", s.requireMachine(s.auth.RequireAuthFunc(s.handleAudioEvent)))

	// Egress proxy management
	mux.HandleFunc("POST /egress/approve", s.requireMachine(s.auth.RequireAuthFunc(s.handleEgressApprove)))
	mux.HandleFunc("POST /egress/revoke", s.requireMachine(s.auth.RequireAuthFunc(s.handleEgressRevoke)))
	mux.HandleFunc("GET /egress/pending", s.requireMachine(s.auth.RequireAuthFunc(s.handleEgressPending)))
	mux.HandleFunc("GET /egress/allowlist", s.requireMachine(s.auth.RequireAuthFunc(s.handleEgressAllowlist)))
	mux.HandleFunc("POST /egress/block-default", s.requireMachine(s.auth.RequireAuthFunc(s.handleEgressBlockDefault)))
	mux.HandleFunc("DELETE /egress/block-default/{pattern}", s.requireMachine(s.auth.RequireAuthFunc(s.handleEgressUnblockDefault)))

	return mux
}

// refusePTYSpawns makes every PTY spawn fail with E79770 and logs loudly.
// REVISION: main-v46-egress-fail-closed
func refusePTYSpawns(reason string) {
	pty.RefuseSpawns(reason)
	for i := 0; i < 3; i++ {
		log.Printf("[egress-kernel] !!! FAIL CLOSED: EGRESS_PROXY_ENABLED=true but egress isolation is unavailable — ALL PTY CREATION IS REFUSED (E79770): %s", reason)
	}
}

// setupKernelEgress installs every kernel egress layer and activates the UID
// pool. It returns the first failure; the pool is only initialised when all
// layers succeeded.
//
// Startup order is critical for client fallback correctness.
// REVISION: main-v29-socket-init-order
//
// mcp-bridge and xdg-open detect pool mode by testing whether the socket
// file exists (os.Stat / test -S). The invariant they rely on:
//
//	socket file exists → pool is initialised (GetPool() != nil)
//
// To guarantee this we must not create the socket file until ALL
// preconditions are satisfied. Order:
//  1. iptables  — no disk side-effect; safe to try first
//  2. socket    — creates the file; only reached if iptables succeeded
//  3. InitPool  — only reached if socket is ready
//
// The HTTP servers have not started yet at this point, so the brief
// window between socket creation (step 2) and InitPool (step 3) is safe:
// no PTY-creation requests can arrive until ListenAndServe is called.
func setupKernelEgress(server *Server, egressProxy *egress.EgressProxy, mcpLocalPort string) error {
	// Step 1: Install iptables NAT REDIRECT rules.
	if err := setupEgressIptables(); err != nil {
		return fmt.Errorf("iptables NAT setup failed: %w", err)
	}
	// Step 2: Start transparent proxy listener (redirected conns need it).
	if err := egressProxy.StartTransparent(); err != nil {
		return fmt.Errorf("transparent proxy failed: %w", err)
	}
	sandboxGID := pty.LookupSandboxGID()
	if sandboxGID == 0 {
		return fmt.Errorf("'sandbox' group not found — ensure it exists in the image")
	}
	if err := setupPoolMCPIptables(mcpLocalPort); err != nil {
		return fmt.Errorf("failed to block pool UIDs from MCPLocal port: %w", err)
	}
	if err := setupPoolBrowserPortBlock(); err != nil {
		return fmt.Errorf("failed to block pool UIDs from browser ports: %w", err)
	}
	if err := setupPoolEgressDenyIptables(); err != nil {
		// Without default-deny, pool UIDs could bypass the proxy on non-80/443 ports.
		return fmt.Errorf("pool egress default-deny failed: %w", err)
	}
	privSock := NewPrivilegedSocket(server)
	if err := privSock.Start(); err != nil {
		return fmt.Errorf("privileged socket failed to start: %w", err)
	}
	pty.InitPool(sandboxGID)
	log.Printf("[egress-kernel] Kernel enforcement active: uid-owner 2000-2099 → transparent proxy port %d, MCPLocal port %s blocked", egress.TransparentPort, mcpLocalPort)
	return nil
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	// Stays 200 when PTY spawns are refused (fail-closed egress): the server is up
	// and this is where the reason is surfaced. REVISION: main-v46-egress-fail-closed
	resp := map[string]any{"status": "ok", "revision": mainRevision}
	if reason := pty.SpawnRefusal(); reason != "" {
		resp["pty_spawn_refused"] = "E79770: " + reason
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// handleListSessions returns active session IDs (for agent discovery on localhost).
// SECURITY: Only exposes session IDs, not dashboard IDs or other metadata,
// to limit information available to arbitrary localhost processes.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	sessions := s.sessions.List()

	type sessionInfo struct {
		ID string `json:"id"`
	}

	result := make([]sessionInfo, len(sessions))
	for i, sess := range sessions {
		result[i] = sessionInfo{
			ID: sess.ID,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"sessions": result})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	// Parse optional dashboard_id and mcp_token from request body
	var req struct {
		DashboardID string `json:"dashboard_id"`
		MCPToken    string `json:"mcp_token"` // Dashboard-scoped token for MCP proxy
	}
	if r.Body != nil && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			// Ignore decode errors - fields are optional
			req.DashboardID = ""
			req.MCPToken = ""
		}
	}
	// Creating the session registers its dashboard-scoped token for this VM's
	// /internal/* calls, so it must precede the allowlist fetch.
	// REVISION: main-v45-session-owned-token
	session, err := s.sessions.Create(req.DashboardID, req.MCPToken)
	if err != nil {
		http.Error(w, "E79706: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := s.ensureEgressAllowlistLoaded(req.DashboardID); err != nil {
		log.Printf("[egress-proxy] Allowlist hydration skipped for dashboard %q: %v", req.DashboardID, err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"id":         session.ID,
		"machine_id": s.machine,
	})
}

// REVISION: egress-allowlist-v3-token-fingerprint
// ensureEgressAllowlistLoaded loads persisted egress allowlist domains from the control plane.
// Safe to call repeatedly; domains are loaded at most once per dashboard.
func (s *Server) ensureEgressAllowlistLoaded(dashboardID string) error {
	dashboardID = strings.TrimSpace(dashboardID)
	if dashboardID == "" {
		return errors.New("dashboard id missing")
	}
	if s.egressProxy == nil {
		return errors.New("egress proxy not running")
	}

	s.egressAllowlistMu.Lock()
	if s.egressAllowlistDashboardID == dashboardID {
		s.egressAllowlistMu.Unlock()
		return nil
	}
	s.egressAllowlistMu.Unlock()

	controlplaneURL := strings.TrimSuffix(os.Getenv("CONTROLPLANE_URL"), "/")
	if controlplaneURL == "" {
		return errors.New("missing CONTROLPLANE_URL")
	}

	url := controlplaneURL + "/internal/dashboards/" + dashboardID + "/egress/allowlist"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if err := cpauth.Apply(req, dashboardID); err != nil {
		return err
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return errors.New("allowlist fetch failed: " + resp.Status + " " + string(body) + " auth=" + credentialKind(req))
	}

	var payload struct {
		Domains         []string `json:"domains"`
		BlockedPatterns []string `json:"blocked_patterns"`
		DeniedDomains   []string `json:"denied_domains"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}

	allowlist := s.egressProxy.Allowlist()
	for _, domain := range payload.Domains {
		domain = strings.TrimSpace(strings.ToLower(domain))
		if domain == "" {
			continue
		}
		allowlist.AddUserDomain(domain, "persisted-"+dashboardID)
	}
	for _, pattern := range payload.BlockedPatterns {
		allowlist.BlockDefault(pattern)
	}
	for _, domain := range payload.DeniedDomains {
		domain = strings.TrimSpace(strings.ToLower(domain))
		if domain == "" {
			continue
		}
		allowlist.AddDeniedDomain(domain, "persisted-"+dashboardID)
	}

	s.egressAllowlistMu.Lock()
	s.egressAllowlistDashboardID = dashboardID
	s.egressAllowlistMu.Unlock()
	log.Printf("[egress-proxy] Loaded %d persisted allowlist domains, %d blocked defaults, and %d denied domains for dashboard %s", len(payload.Domains), len(payload.BlockedPatterns), len(payload.DeniedDomains), dashboardID)
	return nil
}

// credentialKind names which control plane credential a request carries, for logs.
func credentialKind(req *http.Request) string {
	switch {
	case req.Header.Get("X-Dashboard-Token") != "":
		return "dashboard-token"
	case req.Header.Get("X-Internal-Token") != "":
		return "internal-token"
	default:
		return "none"
	}
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	sessionId := r.PathValue("sessionId")
	if err := s.sessions.Delete(sessionId); err != nil {
		http.Error(w, "E79707: "+err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListPTYs(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}
	ptys := session.ListPTYs()

	type ptyInfo struct {
		ID string `json:"id"`
	}
	ptyList := make([]ptyInfo, len(ptys))
	for i, p := range ptys {
		ptyList[i] = ptyInfo{ID: p.ID}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"ptys": ptyList,
	})
}

// REVISION: working-dir-v2-handler-logging
func (s *Server) handleCreatePTY(w http.ResponseWriter, r *http.Request) {
	// Fail closed: egress isolation failed at startup. REVISION: main-v46-egress-fail-closed
	if reason := pty.SpawnRefusal(); reason != "" {
		http.Error(w, pty.ErrSpawnRefused.Error()+": "+reason, http.StatusServiceUnavailable)
		return
	}
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	// Parse optional fields from request body
	var req struct {
		CreatorID        string `json:"creator_id"`
		Command          string `json:"command"`
		PtyID            string `json:"pty_id"`            // Control plane can provide pre-generated ID
		IntegrationToken string `json:"integration_token"` // JWT for policy gateway auth
		WorkingDir       string `json:"working_dir"`       // Relative path within workspace
		ExecutionID      string `json:"execution_id"`      // Schedule execution tracking ID
		MCPToken         string `json:"mcp_token"`         // Fresh dashboard token (replaces a dropped one)
		AutoSleep        *bool  `json:"auto_sleep"`        // Dashboard's Auto sleep (absent = leave as is; default on)
		// The terminal's Auto-approve flagged commands (Gemini CLI): answer its
		// untrusted-flags prompt with "Allow once". REVISION: main-v52-gemini-auto-approve
		AutoApproveFlagged bool `json:"auto_approve_flagged"`
		ModelSelection     *struct {
			Provider        string `json:"provider"`
			Model           string `json:"model"`
			ContextWindow   int    `json:"contextWindow"`
			MaxOutputTokens int    `json:"maxOutputTokens"`
			BaseURL         string `json:"baseUrl"`
			Format          string `json:"format"`
			SecretName      string `json:"secretName"`
		} `json:"model_selection"` // Per-PTY OpenRouter / custom-endpoint override
	}
	if r.Body != nil {
		json.NewDecoder(r.Body).Decode(&req) // Ignore errors - all fields are optional
	}
	// A fresh dashboard token rides along with every PTY creation so a VM whose
	// token cpauth dropped (E79393/E79395/E79398) gets a working one back. Bound
	// to the session's own dashboard, never one named by the request.
	// REVISION: main-v46-egress-fail-closed
	if req.MCPToken != "" {
		session.SetDashboardToken(req.MCPToken)
	}
	// The dashboard's Auto sleep rides along too, so a new VM or session learns it
	// before its first terminal could idle out. REVISION: main-v51-auto-sleep
	if req.AutoSleep != nil {
		session.SetAutoSleep(*req.AutoSleep)
	}

	// Use CreatePTYWithOptions when any optional field is present
	var ptyInfo *sessions.PTYInfo
	var err error
	hasOpts := req.PtyID != "" || req.IntegrationToken != "" || req.WorkingDir != "" || req.ModelSelection != nil
	if hasOpts {
		opts := sessions.CreatePTYOptions{
			CreatorID:        req.CreatorID,
			Command:          req.Command,
			PtyID:            req.PtyID,
			IntegrationToken: req.IntegrationToken,
			WorkingDir:       req.WorkingDir,
		}
		if req.ModelSelection != nil {
			opts.ModelSelection = &sessions.ModelSelection{
				Provider:        req.ModelSelection.Provider,
				Model:           req.ModelSelection.Model,
				ContextWindow:   req.ModelSelection.ContextWindow,
				MaxOutputTokens: req.ModelSelection.MaxOutputTokens,
				BaseURL:         req.ModelSelection.BaseURL,
				Format:          req.ModelSelection.Format,
				SecretName:      req.ModelSelection.SecretName,
			}
		}
		ptyInfo, err = session.CreatePTYWithOptions(opts)
	} else {
		ptyInfo, err = session.CreatePTY(req.CreatorID, req.Command, "")
	}

	if err != nil {
		log.Printf("[handleCreatePTY] E79708 PTY creation failed: sessionId=%s command=%q ptyId=%q workingDir=%q err=%v",
			r.PathValue("sessionId"), req.Command, req.PtyID, req.WorkingDir, err)
		if errors.Is(err, sessions.ErrInvalidPTYID) {
			http.Error(w, "E79755: "+err.Error(), http.StatusBadRequest)
			return
		}
		if errors.Is(err, pty.ErrSpawnRefused) {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "E79708: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Gemini's untrusted-flags prompt ignores --yolo; when the terminal asks for it,
	// answer it for an unattended agent. Only that dialog is ever answered, and each
	// answer is logged. REVISION: main-v52-gemini-auto-approve
	if req.AutoApproveFlagged && ptyInfo.Hub != nil {
		approver := geminiapprove.New(ptyInfo.Hub, ptyInfo.ID)
		ptyInfo.Hub.AddOutputWatcher(approver.Observe)
		ptyInfo.Hub.AddOnStop(approver.Stop)
	}

	// Store execution ID and register process-exit callback BEFORE responding.
	// This ensures the callback is in place before the command can finish.
	// REVISION: server-side-cron-v3-exec-id-at-creation
	if req.ExecutionID != "" {
		ptyID := ptyInfo.ID
		execID := req.ExecutionID
		session.SetExecutionID(ptyID, execID)
		ptyInfo.Hub.AddOnStop(func() {
			// Use captured execID, not a live lookup, to avoid the reuse problem
			if eid := session.GetExecutionID(ptyID); eid == execID {
				session.SetExecutionID(ptyID, "") // Clear to prevent duplicate from agent-stopped
				go s.notifyExecutionPtyCompleted(session.DashboardID, execID, ptyID, "process_exit", "")
			}
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{"id": ptyInfo.ID})
}

func (s *Server) requireMachine(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Sandbox-Machine-ID")
		if target == "" || s.machine == "" || target == s.machine {
			next(w, r)
			return
		}

		log.Printf("[requireMachine] Fly-Replay: %s %s → target=%s (this=%s)", r.Method, r.URL.Path, target, s.machine)
		w.Header().Set("Fly-Replay", "instance="+target)
		w.WriteHeader(http.StatusConflict)
	}
}

func sandboxMachineID() string {
	if id := os.Getenv("FLY_MACHINE_ID"); id != "" {
		return id
	}
	if id := os.Getenv("FLY_ALLOC_ID"); id != "" {
		return id
	}
	return ""
}

// getSessionOrError retrieves a session by ID and returns it.
// If the session doesn't exist, it writes a 404 error response and returns nil.
func (s *Server) getSessionOrError(w http.ResponseWriter, sessionId string) *sessions.Session {
	session, err := s.sessions.Get(sessionId)
	if err != nil {
		http.Error(w, "E79709: "+err.Error(), http.StatusNotFound)
		return nil
	}
	return session
}

// writeFSError writes an appropriate HTTP error response for filesystem errors.
func writeFSError(w http.ResponseWriter, err error) {
	switch err {
	case fs.ErrNotFound:
		http.Error(w, "E79710: "+err.Error(), http.StatusNotFound)
	case fs.ErrPathTraversal:
		http.Error(w, "E79711: "+err.Error(), http.StatusBadRequest)
	default:
		http.Error(w, "E79712: "+err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) handleDeletePTY(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}
	if err := session.DeletePTY(r.PathValue("ptyId")); err != nil {
		http.Error(w, "E79713: "+err.Error(), http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleWritePty writes text to an existing PTY via HTTP.
// Used by control plane for server-side automation (schedules, recipes, messaging delivery).
// Bypasses turn-taking — this is a system-level operation.
//
// When execute=true, uses ExecuteSystem (text + 50ms delay + CR) which gives the terminal
// time to process the text before submission. This is important for agentic terminals
// (Claude Code, Gemini CLI, etc.) where the agent prompt needs time to see the input.
// When execute=false (default), uses WriteSystem (text + CR concatenated) for raw writes.
//
// REVISION: messaging-v1-execute-param
func (s *Server) handleWritePty(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	ptyId := r.PathValue("ptyId")
	hub := session.GetHub(ptyId)
	if hub == nil {
		http.Error(w, "E79750: PTY not found", http.StatusNotFound)
		return
	}

	var req struct {
		Text    string `json:"text"`
		Execute bool   `json:"execute"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "E79751: Invalid request body", http.StatusBadRequest)
		return
	}

	// Note: No execution ID tracking here. Writes to existing PTYs are fire-and-forget
	// from the control plane's perspective. The control plane marks the execution completed
	// immediately after dispatching the command. Only newly created PTYs (handleCreatePTY)
	// use execution ID tracking with process-exit callbacks.

	if req.Text != "" {
		if req.Execute {
			// Execute mode: text + 50ms delay + CR (for agentic terminals)
			// Empty userID = system caller, bypasses turn-taking/soft-lock
			if _, err := hub.Execute("", req.Text); err != nil {
				http.Error(w, "E79752: Failed to execute on PTY", http.StatusInternalServerError)
				return
			}
		} else {
			// Raw write mode: text + CR concatenated (for shell commands)
			data := []byte(req.Text + "\r")
			if _, err := hub.WriteSystem(data); err != nil {
				http.Error(w, "E79752: Failed to write to PTY", http.StatusInternalServerError)
				return
			}
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStartAgent(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	agent, err := session.StartAgent(sessions.AgentTypeClaude)
	if err != nil {
		if err == sessions.ErrAgentExists {
			http.Error(w, "E79714: "+err.Error(), http.StatusConflict)
		} else {
			http.Error(w, "E79715: "+err.Error(), http.StatusInternalServerError)
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"id":    agent.ID(),
		"state": string(agent.State()),
	})
}

func (s *Server) handleGetAgent(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	agent, err := session.GetAgent()
	if err != nil {
		http.Error(w, "E79716: "+err.Error(), http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"id":    agent.ID(),
		"state": string(agent.State()),
	})
}

func (s *Server) handlePauseAgent(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	agent, err := session.GetAgent()
	if err != nil {
		http.Error(w, "E79716: "+err.Error(), http.StatusNotFound)
		return
	}

	if err := agent.Pause(); err != nil {
		http.Error(w, "E79717: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"state": string(agent.State())})
}

func (s *Server) handleResumeAgent(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	agent, err := session.GetAgent()
	if err != nil {
		http.Error(w, "E79716: "+err.Error(), http.StatusNotFound)
		return
	}

	if err := agent.Resume(); err != nil {
		http.Error(w, "E79718: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"state": string(agent.State())})
}

func (s *Server) handleStopAgent(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	if err := session.StopAgent(); err != nil {
		http.Error(w, "E79719: "+err.Error(), http.StatusNotFound)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// Filesystem handlers

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	path := r.URL.Query().Get("path")
	if path == "" {
		path = "/"
	}

	recursive := r.URL.Query().Get("recursive") == "true"

	if recursive {
		// Walk the full tree for snapshot/cache use cases
		var entries []fs.FileInfo
		entryCount := 0
		err := session.Workspace().Walk(path, func(_ string, info fs.FileInfo) error {
			if entryCount >= maxRecursiveEntries {
				return errTooManyEntries
			}
			entries = append(entries, info)
			entryCount++
			return nil
		})
		if err != nil {
			if errors.Is(err, errTooManyEntries) {
				http.Error(w, "E79753: Too many files to list", http.StatusRequestEntityTooLarge)
				return
			}
			writeFSError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"files": entries})
		return
	}

	entries, err := session.Workspace().List(path)
	if err != nil {
		writeFSError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"files": entries})
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "E79705: path parameter required", http.StatusBadRequest)
		return
	}

	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	info, err := session.Workspace().Stat(path)
	if err != nil {
		writeFSError(w, err)
		return
	}
	if info.Size > maxFileSizeBytes {
		http.Error(w, "E79754: File too large", http.StatusRequestEntityTooLarge)
		return
	}

	data, err := session.Workspace().Read(path)
	if err != nil {
		writeFSError(w, err)
		return
	}

	// Redact known session secret values before the bytes leave the box.
	// Mirrors PTY output redaction (Hub.redactSecrets) so a secret written to
	// disk can't be exfiltrated via the authenticated file-read / export path.
	data = redactFileSecrets(data, session.GetSecretValues())

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(data)
}

// redactFileSecrets replaces secret values with asterisks in file bytes.
// Unlike the PTY path there is no cross-chunk tail buffer (the whole file is in
// memory). session.GetSecretValues() already filters to values >= 8 bytes.
func redactFileSecrets(data []byte, secrets []string) []byte {
	for _, secret := range secrets {
		b := []byte(secret)
		if len(b) >= 8 && bytes.Contains(data, b) {
			data = bytes.ReplaceAll(data, b, bytes.Repeat([]byte("*"), len(b)))
		}
	}
	return data
}

func (s *Server) handlePutFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "E79705: path parameter required", http.StatusBadRequest)
		return
	}

	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxFileSizeBytes)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "E79754: File too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "E79720: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := session.Workspace().Write(path, data); err != nil {
		writeFSError(w, err)
		return
	}

	w.WriteHeader(http.StatusCreated)
}

// handleImportWorkspace extracts a gzipped tar (request body) into the session
// workspace — the bulk equivalent of many PUT /file calls (one request instead
// of one per file). Each entry is written via Workspace().Write, which scopes
// to /workspace and rejects traversal/symlink escapes, so path safety is
// inherited (no separate tar-slip handling needed). Directories and non-regular
// entries are skipped (parent dirs are created on file write).
func (s *Server) handleImportWorkspace(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxWorkspaceImportBytes)
	written, skipped, err := extractTarGzToWorkspace(session.Workspace(), r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "E79761: import too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "E79762: "+err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"written": written, "skipped": skipped})
}

// extractTarGzToWоrkspace extracts a gzipped tar stream into the workspace.
// Regular files are written via Workspace.Write (which scopes to /workspace and
// rejects ".." / symlink escapes — so a hostile entry is counted as skipped, not
// an error). Directories and other entry types are ignored. Returns
// (written, skipped). A malformed gzip/tar (or oversized body) is a hard error.
func extractTarGzToWorkspace(ws *fs.Workspace, body io.Reader) (int, int, error) {
	gz, err := gzip.NewReader(body)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid gzip stream: %w", err)
	}
	defer gz.Close()

	// Bound total decompressed bytes (gzip-bomb guard) and total entry count.
	tr := tar.NewReader(&cappedReader{r: gz, limit: maxImportDecompressedBytes})
	written, skipped := 0, 0
	entries := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return written, skipped, err
		}
		entries++
		if entries > maxImportEntries {
			return written, skipped, errImportTooLarge
		}
		if hdr.Typeflag != tar.TypeReg {
			continue // dirs/symlinks/etc — files carry their own parent path
		}
		if hdr.Size > maxFileSizeBytes {
			skipped++
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxFileSizeBytes+1))
		if err != nil {
			return written, skipped, err
		}
		if int64(len(data)) > maxFileSizeBytes {
			skipped++
			continue
		}
		// Write() scopes to the workspace and rejects ".." / symlink escapes.
		// Bound each write: on the desktop, the workspace is a host-shared mount
		// (virtiofs) and a guest write to a file the *host* holds open (Spotlight,
		// QuickLook, …) blocks indefinitely — even via temp+rename. A per-file
		// timeout skips such a file so one stuck entry can't hang the whole import
		// (matching the per-file PUT path's resilience). On real cloud ext4 writes
		// never stall, so this never trips. The goroutine for a stuck write leaks
		// until the host releases the file — bounded and desktop-only.
		done := make(chan error, 1)
		name := hdr.Name
		go func() { done <- ws.Write(name, data) }()
		select {
		case err := <-done:
			if err != nil {
				if errors.Is(err, fs.ErrPathTraversal) {
					skipped++
					continue // hostile entry — skip, don't abort the whole import
				}
				return written, skipped, err
			}
			written++
		case <-time.After(10 * time.Second):
			skipped++ // host-held file over virtiofs; skip and move on
		}
	}
	return written, skipped, nil
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "E79705: path parameter required", http.StatusBadRequest)
		return
	}

	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	if err := session.Workspace().Delete(path); err != nil {
		writeFSError(w, err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleStatFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "E79705: path parameter required", http.StatusBadRequest)
		return
	}

	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	info, err := session.Workspace().Stat(path)
	if err != nil {
		writeFSError(w, err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(info)
}

// validateLocalEventAuth is an inner defense-in-depth check for event handlers.
// Called after requireLocalPTYAuth middleware has already validated the secret.
// Kept as a redundant check; in pool mode poolModeGuard returns 503 first.
// REVISION: main-v28-direct-dispatch
func (s *Server) validateLocalEventAuth(w http.ResponseWriter, session *sessions.Session, ptyId string, r *http.Request) bool {
	mcpSecret := r.Header.Get("X-MCP-Secret")
	storedSecret := session.GetMCPSecret(ptyId)

	if storedSecret == "" || mcpSecret == "" || subtle.ConstantTimeCompare([]byte(mcpSecret), []byte(storedSecret)) != 1 {
		log.Printf("[event-auth] Rejected event for PTY %s: invalid or missing X-MCP-Secret (storedEmpty=%v, headerEmpty=%v)",
			ptyId, storedSecret == "", mcpSecret == "")
		http.Error(w, "E79847: Invalid event authentication", http.StatusForbidden)
		return false
	}

	return true
}

// handleAudioEvent broadcasts an audio event to all WebSocket clients of a PTY
func (s *Server) handleAudioEvent(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}
	ptyId := r.PathValue("ptyId")
	if !s.validateLocalEventAuth(w, session, ptyId, r) {
		return
	}
	s.handleAudioEventForPTY(w, session, ptyId, r.Body)
}

// handleTtsStatusEvent broadcasts TTS status or notice events to all WebSocket clients of a PTY
func (s *Server) handleTtsStatusEvent(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}
	ptyId := r.PathValue("ptyId")
	if !s.validateLocalEventAuth(w, session, ptyId, r) {
		return
	}
	s.handleTtsStatusEventForPTY(w, session, ptyId, r.Body)
}

// handleAgentStopped broadcasts an agent_stopped event to all WebSocket clients of a PTY.
// This is called by native stop hooks from agentic coders (Claude Code, Gemini CLI, etc.)
// SECURITY: Validates MCP secret to prevent forged completion callbacks that could
// trigger control-plane job completions from arbitrary sandbox processes.
func (s *Server) handleAgentStopped(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}
	ptyId := r.PathValue("ptyId")
	if !s.validateLocalEventAuth(w, session, ptyId, r) {
		return
	}
	s.handleAgentStoppedForPTY(w, session, ptyId, r.Body)
}

// handleToolsChanged broadcasts a tools_changed event to all WebSocket clients of a PTY.
// Called by mcp-bridge when it detects integration tools have been loaded or removed.
// The frontend uses this to show a "restart to apply" banner for agents that don't
// support dynamic tool list updates (e.g., Codex CLI).
// REVISION: tools-changed-v1-restart-prompt
func (s *Server) handleToolsChanged(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}
	ptyId := r.PathValue("ptyId")
	if !s.validateLocalEventAuth(w, session, ptyId, r) {
		return
	}
	s.handleToolsChangedForPTY(w, session, ptyId, r.Body)
}

// notifyExecutionPtyCompleted calls the control plane to report that a schedule-triggered PTY has completed.
// Called asynchronously (goroutine) when agent_stopped fires for a PTY with execution context.
// REVISION: server-side-cron-v1-agent-stopped-callback
func (s *Server) notifyExecutionPtyCompleted(dashboardID, executionId, ptyId, reason, lastMessage string) {
	controlplaneURL := os.Getenv("CONTROLPLANE_URL")

	if controlplaneURL == "" {
		log.Printf("[execution-callback] Cannot notify control plane: missing CONTROLPLANE_URL")
		return
	}

	status := "completed"
	switch reason {
	case "error", "crash":
		status = "failed"
	case "timeout", "timed_out", "context_deadline_exceeded":
		status = "timed_out"
	}

	payload := map[string]string{
		"ptyId":       ptyId,
		"status":      status,
		"lastMessage": lastMessage,
	}
	if status == "failed" || status == "timed_out" {
		payload["error"] = reason + ": " + lastMessage
	}
	body, _ := json.Marshal(payload)

	url := controlplaneURL + "/internal/schedule-executions/" + executionId + "/pty-completed"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		log.Printf("[execution-callback] Failed to create request: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if err := cpauth.Apply(req, dashboardID); err != nil {
		log.Printf("[execution-callback] Cannot notify control plane for execution %s: %v", executionId, err)
		return
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[execution-callback] Failed to notify control plane for execution %s: %v", executionId, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		log.Printf("[execution-callback] Control plane returned %d for execution %s", resp.StatusCode, executionId)
	} else {
		log.Printf("[execution-callback] Notified control plane: execution %s PTY %s → %s", executionId, ptyId, status)
	}
}

// handleScrollback returns recent PTY output from the scrollback ring buffer.
// Used by agent stop hooks as a fallback when the transcript doesn't contain the text response.
func (s *Server) handleScrollback(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}
	ptyId := r.PathValue("ptyId")
	if !s.validateLocalEventAuth(w, session, ptyId, r) {
		return
	}
	s.handleScrollbackForPTY(w, session, ptyId)
}

// handleAudioEventForPTY is the auth-free core of handleAudioEvent.
// Called directly by the privileged Unix socket handler after SO_PEERCRED auth.
// REVISION: main-v28-direct-dispatch
func (s *Server) handleAudioEventForPTY(w http.ResponseWriter, session *sessions.Session, ptyID string, body io.Reader) {
	hub := session.GetHub(ptyID)
	if hub == nil {
		http.Error(w, "E79730: PTY not found", http.StatusNotFound)
		return
	}

	var req struct {
		Action string `json:"action"`
		Path   string `json:"path"`
		Data   string `json:"data"`
		Format string `json:"format"`
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		http.Error(w, "E79731: Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Action == "" {
		req.Action = "play"
	}

	hub.BroadcastAudio(pty.AudioEvent{
		Action: req.Action,
		Path:   req.Path,
		Data:   req.Data,
		Format: req.Format,
	})

	w.WriteHeader(http.StatusNoContent)
}

// handleTtsStatusEventForPTY is the auth-free core of handleTtsStatusEvent.
// Called directly by the privileged Unix socket handler after SO_PEERCRED auth.
// REVISION: main-v28-direct-dispatch
func (s *Server) handleTtsStatusEventForPTY(w http.ResponseWriter, session *sessions.Session, ptyID string, body io.Reader) {
	hub := session.GetHub(ptyID)
	if hub == nil {
		http.Error(w, "E79732: PTY not found", http.StatusNotFound)
		return
	}

	var req struct {
		Action      string `json:"action"`
		Enabled     bool   `json:"enabled"`
		Initialized bool   `json:"initialized"`
		Mode        string `json:"mode"`
		Provider    string `json:"provider"`
		Voice       string `json:"voice"`
		Level       string `json:"level"`
		Message     string `json:"message"`
		Category    string `json:"category"`
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		http.Error(w, "E79733: Invalid request body", http.StatusBadRequest)
		return
	}

	switch req.Action {
	case "notice":
		hub.BroadcastTalkitoNotice(pty.TalkitoNoticeEvent{
			Level:    req.Level,
			Message:  req.Message,
			Category: req.Category,
		})
	default:
		hub.BroadcastTtsStatus(pty.TtsStatusEvent{
			Enabled:     req.Enabled,
			Initialized: req.Initialized,
			Mode:        req.Mode,
			Provider:    req.Provider,
			Voice:       req.Voice,
		})
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleAgentStoppedForPTY is the auth-free core of handleAgentStopped.
// Called directly by the privileged Unix socket handler after SO_PEERCRED auth.
// REVISION: main-v28-direct-dispatch
func (s *Server) handleAgentStoppedForPTY(w http.ResponseWriter, session *sessions.Session, ptyID string, body io.Reader) {
	hub := session.GetHub(ptyID)
	if hub == nil {
		http.Error(w, "E79734: PTY not found", http.StatusNotFound)
		return
	}

	var req struct {
		Agent       string `json:"agent"`
		LastMessage string `json:"lastMessage"`
		Reason      string `json:"reason"`
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		http.Error(w, "E79735: Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Agent == "" {
		req.Agent = "unknown"
	}
	if req.Reason == "" {
		req.Reason = "complete"
	}
	if len(req.LastMessage) > 4096 {
		req.LastMessage = req.LastMessage[:4096]
	}

	hub.BroadcastAgentStopped(pty.AgentStoppedEvent{
		Agent:       req.Agent,
		LastMessage: req.LastMessage,
		Reason:      req.Reason,
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	})

	if execId := session.GetExecutionID(ptyID); execId != "" {
		session.SetExecutionID(ptyID, "")
		go s.notifyExecutionPtyCompleted(session.DashboardID, execId, ptyID, req.Reason, req.LastMessage)
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleToolsChangedForPTY is the auth-free core of handleToolsChanged.
// Called directly by the privileged Unix socket handler after SO_PEERCRED auth.
// REVISION: main-v28-direct-dispatch
func (s *Server) handleToolsChangedForPTY(w http.ResponseWriter, session *sessions.Session, ptyID string, body io.Reader) {
	hub := session.GetHub(ptyID)
	if hub == nil {
		http.Error(w, "E79740: PTY not found", http.StatusNotFound)
		return
	}

	var req struct {
		OldCount int `json:"oldCount"`
		NewCount int `json:"newCount"`
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		http.Error(w, "E79741: Invalid request body", http.StatusBadRequest)
		return
	}

	log.Printf("[tools-changed] PTY %s: tools %d -> %d", ptyID, req.OldCount, req.NewCount)

	hub.BroadcastToolsChanged(pty.ToolsChangedEvent{
		OldCount:  req.OldCount,
		NewCount:  req.NewCount,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	})

	w.WriteHeader(http.StatusNoContent)
}

// handleScrollbackForPTY is the auth-free core of handleScrollback.
// Called directly by the privileged Unix socket handler after SO_PEERCRED auth.
// REVISION: main-v28-direct-dispatch
func (s *Server) handleScrollbackForPTY(w http.ResponseWriter, session *sessions.Session, ptyID string) {
	hub := session.GetHub(ptyID)
	if hub == nil {
		http.Error(w, "E79736: PTY not found", http.StatusNotFound)
		return
	}

	text := hub.Scrollback(16 * 1024)
	w.Header().Set("Content-Type", "text/plain")
	w.Write([]byte(text))
}

// handleAnthropicKey returns the brokered ANTHROPIC_API_KEY for Claude Code's apiKeyHelper.
// Authenticated by a dedicated per-PTY X-Api-Key-Token (NOT ORCABOT_MCP_SECRET).
// This token can only fetch ANTHROPIC_API_KEY; it grants access to no other resource.
// Present on MCPLocalHandler in both pool and non-pool mode because hooks.go always
// writes this TCP URL into .claude/settings.local.json.
func (s *Server) handleAnthropicKey(w http.ResponseWriter, r *http.Request) {
	session := s.getSessionOrError(w, r.PathValue("sessionId"))
	if session == nil {
		return
	}

	ptyId := r.PathValue("ptyId")

	token := r.Header.Get("X-Api-Key-Token")
	storedToken := session.GetApiKeyToken(ptyId)
	if storedToken == "" || token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(storedToken)) != 1 {
		http.Error(w, "E79742: Invalid api key token", http.StatusForbidden)
		return
	}

	if session.GetHub(ptyId) == nil {
		http.Error(w, "E79736: PTY not found", http.StatusNotFound)
		return
	}

	key := session.Broker().GetAnthropicKey(session.ID)
	if key == "" {
		http.Error(w, "E79743: Anthropic key not brokered for this session", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "text/plain")
	w.Write([]byte(key))
}

// forwardEgressAudit sends runtime egress decisions to the control plane audit log.
// User decisions are logged by the control plane approve endpoint; here we add the
// runtime-only decisions (default_allowed and timeout).
func (s *Server) forwardEgressAudit(event egress.AuditEvent) {
	if event.Decision != egress.DecisionDefault && event.Decision != egress.DecisionTimeout {
		return
	}

	dashboardID := strings.TrimSpace(os.Getenv("DASHBOARD_ID"))
	if dashboardID == "" {
		s.egressAllowlistMu.Lock()
		dashboardID = s.egressAllowlistDashboardID
		s.egressAllowlistMu.Unlock()
	}
	if dashboardID == "" {
		return
	}

	controlplaneURL := strings.TrimSuffix(os.Getenv("CONTROLPLANE_URL"), "/")
	if controlplaneURL == "" {
		return
	}

	body, err := json.Marshal(map[string]interface{}{
		"domain":   event.Domain,
		"port":     event.Port,
		"decision": event.Decision,
	})
	if err != nil {
		return
	}

	url := controlplaneURL + "/internal/dashboards/" + dashboardID + "/egress/audit"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if err := cpauth.Apply(req, dashboardID); err != nil {
		return
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[egress-audit] failed to post audit event %s %s:%d: %v", event.Decision, event.Domain, event.Port, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		log.Printf("[egress-audit] control plane returned %d for %s %s:%d: %s", resp.StatusCode, event.Decision, event.Domain, event.Port, string(respBody))
	}
}

// broadcastToSessionHubs fans a raw JSON event out to all of a session's PTY hubs.
func broadcastToSessionHubs(session *sessions.Session, event []byte) {
	for _, ptyInfo := range session.ListPTYs() {
		if hub := session.GetHub(ptyInfo.ID); hub != nil {
			hub.BroadcastRawJSON(event)
		}
	}
}

// broadcastEgressApproval broadcasts an egress approval request to all connected WebSocket clients.
// Called by the egress proxy when a connection to an unknown domain is held.
// REVISION: egress-proxy-v1-broadcast
func (s *Server) broadcastEgressApproval(req egress.ApprovalRequest) {
	event, _ := json.Marshal(map[string]interface{}{
		"type":       "egress_approval_needed",
		"domain":     req.Domain,
		"port":       req.Port,
		"request_id": req.RequestID,
	})
	for _, session := range s.sessions.List() {
		broadcastToSessionHubs(session, event)
	}
}

// broadcastModelProviderError surfaces an upstream model-provider error (e.g. an
// OpenRouter 429/402) to the dashboard as a toast. Scoped to the originating
// session and debounced per session+status so a harness retry storm shows once.
// REVISION: provider-error-toast-v1
func (s *Server) broadcastModelProviderError(e broker.ProviderError) {
	// Debounce: at most one toast per (session, status) every 20s.
	key := e.SessionID + ":" + strconv.Itoa(e.Status)
	s.providerErrMu.Lock()
	if last, ok := s.providerErrLast[key]; ok && time.Since(last) < 20*time.Second {
		s.providerErrMu.Unlock()
		return
	}
	s.providerErrLast[key] = time.Now()
	s.providerErrMu.Unlock()

	log.Printf("[provider-error] session=%s provider=%s status=%d title=%q", e.SessionID, e.Provider, e.Status, e.Title)

	event, _ := json.Marshal(map[string]interface{}{
		"type":     "model_provider_error",
		"provider": e.Provider,
		"status":   e.Status,
		"title":    e.Title,
		"message":  e.Message,
		"hint":     e.Hint,
	})
	if sess, err := s.sessions.Get(e.SessionID); err == nil {
		broadcastToSessionHubs(sess, event)
	}
}

// broadcastEgressResolution broadcasts an egress approval resolution to all connected clients.
// Called by the egress proxy when a held request resolves (approve/deny/timeout).
func (s *Server) broadcastEgressResolution(res egress.ApprovalResolution) {
	event, _ := json.Marshal(map[string]interface{}{
		"type":       "egress_approval_resolved",
		"domain":     res.Domain,
		"port":       res.Port,
		"request_id": res.RequestID,
		"decision":   res.Decision,
	})
	for _, session := range s.sessions.List() {
		broadcastToSessionHubs(session, event)
	}
}

// handleEgressApprove delivers a user decision for a held egress connection.
// Called by the control plane after the user responds to the approval dialog.
func (s *Server) handleEgressApprove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Domain    string `json:"domain"`
		RequestID string `json:"request_id"`
		Decision  string `json:"decision"` // "allow_once", "allow_always", "deny"
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "E79860: Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Domain == "" || req.RequestID == "" || req.Decision == "" {
		http.Error(w, "E79861: domain, request_id, and decision required", http.StatusBadRequest)
		return
	}

	if req.Decision != egress.DecisionAllowOnce && req.Decision != egress.DecisionAllowAlways &&
		req.Decision != egress.DecisionDeny && req.Decision != egress.DecisionDenyAlways {
		http.Error(w, "E79862: invalid decision value", http.StatusBadRequest)
		return
	}

	if s.egressProxy == nil {
		http.Error(w, "E79863: egress proxy not running", http.StatusServiceUnavailable)
		return
	}

	resolved := s.egressProxy.Resolve(req.RequestID, req.Domain, req.Decision)
	if !resolved {
		http.Error(w, "E79864: no pending approval for request_id/domain", http.StatusNotFound)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleEgressRevoke removes a domain from the runtime allow/deny sets.
// Called by the control plane when a user revokes an always-allowed domain or
// lifts a permanent deny ("deny always"). Clearing both is idempotent and safe.
func (s *Server) handleEgressRevoke(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Domain string `json:"domain"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "E79865: Invalid request body", http.StatusBadRequest)
		return
	}
	if req.Domain == "" {
		http.Error(w, "E79866: domain required", http.StatusBadRequest)
		return
	}
	if s.egressProxy == nil {
		http.Error(w, "E79867: egress proxy not running", http.StatusServiceUnavailable)
		return
	}
	s.egressProxy.Allowlist().RemoveUserDomain(req.Domain)
	s.egressProxy.Allowlist().RemoveDeniedDomain(req.Domain)
	log.Printf("[egress] Revoked domain from runtime allow/deny sets: %s", req.Domain)
	w.WriteHeader(http.StatusNoContent)
}

// handleEgressPending returns the list of currently pending egress approvals.
func (s *Server) handleEgressPending(w http.ResponseWriter, r *http.Request) {
	if s.egressProxy == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"pending": []interface{}{}})
		return
	}

	pending := s.egressProxy.PendingApprovals()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"pending": pending})
}

// handleEgressAllowlist returns the current egress allowlist (default + user-approved domains).
func (s *Server) handleEgressAllowlist(w http.ResponseWriter, r *http.Request) {
	if s.egressProxy == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"defaults": egress.DefaultPatterns(),
			"blocked":  []string{},
			"user":     map[string]string{},
			"denied":   map[string]string{},
		})
		return
	}

	al := s.egressProxy.Allowlist()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"defaults": al.DefaultPatterns(),
		"blocked":  al.BlockedDefaults(),
		"user":     al.UserDomains(),
		"denied":   al.DeniedDomains(),
	})
}

func (s *Server) handleEgressBlockDefault(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Pattern string `json:"pattern"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "E79890: Invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Pattern) == "" {
		http.Error(w, "E79891: pattern required", http.StatusBadRequest)
		return
	}
	if s.egressProxy == nil {
		http.Error(w, "E79892: egress proxy not running", http.StatusServiceUnavailable)
		return
	}
	s.egressProxy.Allowlist().BlockDefault(req.Pattern)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleEgressUnblockDefault(w http.ResponseWriter, r *http.Request) {
	pattern := strings.TrimSpace(r.PathValue("pattern"))
	if pattern == "" {
		http.Error(w, "E79893: pattern required", http.StatusBadRequest)
		return
	}
	if s.egressProxy == nil {
		http.Error(w, "E79894: egress proxy not running", http.StatusServiceUnavailable)
		return
	}
	s.egressProxy.Allowlist().UnblockDefault(pattern)
	w.WriteHeader(http.StatusNoContent)
}
