# OrcaBot Sandbox Image
# Multi-stage build: Go server + Claude Code sandbox environment

# =============================================================================
# Stage 1: Build Go binary
# =============================================================================
FROM golang:1.23-bookworm@sha256:167053a2bb901972bf2c1611f8f52c44d5fe7e762e5cab213708d82c421614db AS builder

WORKDIR /build

# Copy go mod files first for better caching
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build static binaries
RUN CGO_ENABLED=0 GOOS=linux go build -o /build/orcabot-server ./cmd/server
RUN CGO_ENABLED=0 GOOS=linux go build -o /build/browser-ctl ./cmd/browser-ctl
RUN CGO_ENABLED=0 GOOS=linux go build -o /build/mcp-bridge ./cmd/mcp-bridge
# REVISION: guest-timesync-v1-vsock-step
# Desktop VM only: rc.local starts it (root) so the host can step the guest clock
# over vsock after host sleep. Fly never starts it.
RUN CGO_ENABLED=0 GOOS=linux go build -o /build/orcabot-guest-timesync ./cmd/guest-timesync

# =============================================================================
# Stage 2: Sandbox runtime image
# =============================================================================
FROM debian:bookworm-slim@sha256:8fc23199a66929a35c183c2592c022cd5a99f07fd512fc0e1b9cee4b7329fe2c

# Prevent interactive prompts during package installation
ENV DEBIAN_FRONTEND=noninteractive

# REVISION: sandbox-version-cli-v2-flock-lock
ARG SANDBOX_GIT_COMMIT=unknown
ENV ORCABOT_SANDBOX_VERSION=${SANDBOX_GIT_COMMIT}

# Install system dependencies
RUN apt-get update && apt-get install -y --no-install-recommends \
    # Core utilities
    ca-certificates \
    curl \
    wget \
    git \
    # Minimal init, used as PID 1 so orphaned processes get reaped (see ENTRYPOINT)
    tini \
    # Build essentials (needed for some npm packages)
    build-essential \
    # Python (useful for user scripts)
    python3 \
    python3-pip \
    python3-venv \
    python3-dev \
    # Audio libraries (for talkito/pyaudio)
    portaudio19-dev \
    # Shell utilities
    bash \
    zsh \
    tmux \
    vim \
    nano \
    less \
    jq \
    util-linux \
    # Process management
    procps \
    kmod \
    # Codex sandboxing (avoids "could not find bubblewrap on PATH" warning;
    # otherwise Codex falls back to its bundled bwrap)
    bubblewrap \
    # Networking tools
    openssh-client \
    socat \
    iptables \
    # DHCP client + iproute2: only used by the desktop VM (Virtualization.framework
    # NAT provides a DHCP server; the guest must lease its own address). On Fly the
    # platform configures networking externally, so these sit inert there.
    isc-dhcp-client \
    iproute2 \
    # Browser stack
    chromium \
    xvfb \
    x11vnc \
    websockify \
    # Clean up
    && rm -rf /var/lib/apt/lists/*

# Install noVNC 1.6.0 from GitHub (Debian bookworm ships 1.3.0 which has
# console logging in the Tight decoder path, forcing -notight on x11vnc
# and degrading VNC to Raw encoding ~2.7MB/frame vs ~100-300KB with Tight)
RUN curl -fsSL https://github.com/novnc/noVNC/archive/refs/tags/v1.6.0.tar.gz \
    | tar -xz -C /tmp \
    && rm -rf /usr/share/novnc \
    && mv /tmp/noVNC-1.6.0 /usr/share/novnc \
    && ln -sf /usr/share/novnc/vnc.html /usr/share/novnc/index.html

# Install Node.js 22 (required by Claude Code, Codex, Gemini CLI)
# PINNED (audit F7): the official tarball, verified against its SHA256 from
# https://nodejs.org/dist/v22.24.0/SHASUMS256.txt, replaces `setup_22.x | bash`
# (live script, run as root) and `npm@latest`; npm is the one bundled with Node.
ARG NODE_VERSION=22.24.0
ARG NODE_SHA256_X64=d97f6cf3dcda8aac8401ffc168b0e6b6debb387a10816752e40e4bc88de33fa2
ARG NODE_SHA256_ARM64=2c80687029b236cb3db838be270e061391b6cee0bf32ac9aa303a3f15c405152
RUN apt-get update && apt-get install -y --no-install-recommends xz-utils \
    && rm -rf /var/lib/apt/lists/* \
    && case "$(uname -m)" in \
         x86_64)  NARCH=x64;   NSHA="$NODE_SHA256_X64" ;; \
         aarch64) NARCH=arm64; NSHA="$NODE_SHA256_ARM64" ;; \
         *) echo "unsupported arch $(uname -m)" >&2; exit 1 ;; \
       esac \
    && curl -fsSL -o /tmp/node.tar.xz "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-${NARCH}.tar.xz" \
    && echo "${NSHA}  /tmp/node.tar.xz" | sha256sum -c - \
    && tar -xJf /tmp/node.tar.xz -C /usr/local --strip-components=1 --no-same-owner \
    && rm /tmp/node.tar.xz \
    && node --version && npm --version

# Install Claude Code via the native installer.
# WHY not npm: `npm install -g @anthropic-ai/claude-code` ships the real binary as a
# platform-specific OPTIONAL dependency, which npm's `--omit=optional` (set in this
# image) skips — leaving a shebang-less "native binary not installed" stub that fails
# with "fork/exec /usr/bin/claude: exec format error".
# WHY the symlink dance: the native installer is per-user — it drops a ~250MB
# self-contained binary in $HOME/.local/share/claude and a launcher that resolves it
# from $HOME. Our PTYs run as no-home `pty-NNN` users, so the launcher fails
# ("Failed to install"). The versioned binary itself is HOME-independent, so we point
# /usr/local/bin/claude straight at it in a shared path — works for every pty user.
ENV DISABLE_INSTALLATION_CHECKS=1
# PINNED (audit F7): the installer script is verified by SHA256 and told the
# version; the installer itself checks the binary against the release manifest.
# Bump both together: curl -fsSL https://claude.ai/install.sh | sha256sum
ARG CLAUDE_CODE_VERSION=2.1.358
ARG CLAUDE_INSTALLER_SHA256=2c5506d110560bf618bbe88f678f2c2a0047c86a9c6585fc84976120b1de0b44
RUN curl -fsSL -o /tmp/claude-install.sh https://claude.ai/install.sh \
    && echo "${CLAUDE_INSTALLER_SHA256}  /tmp/claude-install.sh" | sha256sum -c - \
    && bash /tmp/claude-install.sh "${CLAUDE_CODE_VERSION}" \
    && rm /tmp/claude-install.sh \
    && CLAUDE_BIN="$(readlink -f /root/.local/bin/claude)" \
    && install -D -m 0755 "$CLAUDE_BIN" /opt/claude/claude \
    && rm -f /usr/bin/claude \
    && ln -sf /opt/claude/claude /usr/local/bin/claude \
    && rm -rf /root/.local/share/claude /root/.local/state/claude /root/.local/bin/claude \
    && claude --version

# Install Codex CLI (OpenAI)
RUN npm cache clean --force && npm install -g @openai/codex@0.180.0

# Install Gemini CLI (Google)
RUN npm cache clean --force && npm install -g @google/gemini-cli@0.74.1

# Install Antigravity CLI (Google, `agy`): Gemini CLI's successor for Google AI Pro/Ultra
# plans (Gemini CLI stopped serving them on 2026-06-18). Google's installer
# (https://antigravity.google/cli/install.sh) reads a manifest from its update server,
# downloads the build and checks its SHA-512; these are its steps, without its last one
# (`agy install`, which edits shell profiles). The binary goes to /usr/local/bin; agy
# updates itself there when it runs. Sign-in: run `agy` once (Google OAuth, paste the
# code); with no keyring it keeps the token under ~/.gemini/antigravity-cli on /workspace.
# REVISION: antigravity-cli-v1-image
RUN set -eu; \
    base=https://antigravity-cli-auto-updater-974169037036.us-central1.run.app; \
    case "$(uname -m)" in x86_64|amd64) arch=amd64;; aarch64|arm64) arch=arm64;; *) echo "unsupported arch" >&2; exit 1;; esac; \
    m=$(curl -fsSL "$base/manifests/linux_${arch}.json"); \
    get() { echo "$m" | sed -n 's/.*"'"$1"'"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'; }; \
    url=$(get url); sha=$(get sha512); test -n "$url" && test -n "$sha"; \
    d=$(mktemp -d); \
    case "$url" in *.tar.gz*) curl -fsSL -o "$d/p" "$url"; echo "$sha  $d/p" | sha512sum -c -; tar -xzf "$d/p" -C "$d" antigravity; b="$d/antigravity";; \
                   *) curl -fsSL -o "$d/agy" "$url"; echo "$sha  $d/agy" | sha512sum -c -; b="$d/agy";; esac; \
    install -m 0755 "$b" /usr/local/bin/agy; rm -rf "$d"; \
    agy --version

# --- Agents ---
# Installed: Claude Code, Gemini CLI, Antigravity CLI, Codex CLI, OpenCode.
# OpenCode re-enabled for benchmark harnesses (slop-code-bench drives it for
# OpenRouter models, e.g. Kimi). Droid and OpenClaw stay disabled to save space.

# Install OpenCode CLI (PINNED) and move to shared location.
# The installer's default (no --version) queries api.github.com/.../releases/latest,
# which is rate-limited to 60 req/hr per IP unauthenticated — repeated/CI builds hit
# the limit and fail with "Failed to fetch version information". Passing --version
# downloads the release asset directly and skips that API call. Bump as needed
# (latest: https://github.com/anomalyco/opencode/releases).
ARG OPENCODE_VERSION=1.17.20
RUN curl -fsSL https://opencode.ai/install | bash -s -- --version "${OPENCODE_VERSION}" \
    && mv /root/.opencode/bin/opencode /usr/local/bin/opencode

# # Install Droid CLI (Factory)
# RUN curl -fsSL https://app.factory.ai/cli | sh \
#     && if [ -x /root/.local/bin/droid ]; then mv /root/.local/bin/droid /usr/local/bin/droid; fi

# # Install OpenClaw CLI
# RUN npm install -g openclaw@latest

# Install Talkito (voice assistant) - cached, no submodules
# To force update: rebuild with --no-cache or bump a comment here
RUN git clone --depth 1 --no-recurse-submodules https://github.com/robdmac/talkito.git /tmp/talkito \
    && cd /tmp/talkito \
    && pip3 install --break-system-packages . \
    && rm -rf /tmp/talkito

# Install Playwright (browser automation) without bundled browsers
RUN PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 npm install -g playwright

# Strip build-only packages to reduce image size (~300MB savings)
# build-essential/gcc/g++ were needed for native npm modules; python3-dev for pip install.
# Neither is needed at runtime.
# NOTE: Keep /root/.npm — it contains the warmed cache for Claude Code on-demand install.
RUN apt-get update && apt-get purge -y --auto-remove \
    build-essential cpp gcc g++ make python3-dev \
    && rm -rf /var/lib/apt/lists/* /tmp/*

# Install xdg-open wrapper to route URLs into the sandbox browser
COPY docker/xdg-open.sh /usr/local/bin/xdg-open
COPY docker/gio /usr/local/bin/gio
COPY docker/chromium-wrapper.sh /usr/local/bin/chromium-wrapper
COPY docker/orcabot /usr/local/bin/orcabot
RUN chmod +x /usr/local/bin/xdg-open /usr/local/bin/gio /usr/local/bin/chromium-wrapper \
    /usr/local/bin/orcabot \
    && ln -sf /usr/local/bin/xdg-open /usr/local/bin/open \
    && ln -sf /usr/local/bin/xdg-open /usr/local/bin/x-www-browser \
    && ln -sf /usr/local/bin/xdg-open /usr/local/bin/sensible-browser \
    && ln -sf /usr/local/bin/xdg-open /usr/local/bin/google-chrome \
    && ln -sf /usr/local/bin/xdg-open /usr/local/bin/google-chrome-stable \
    && ln -sf /usr/local/bin/xdg-open /usr/local/bin/chrome \
    && ln -sf /usr/local/bin/xdg-open /usr/local/bin/chromium-browser \
    && if [ -x /usr/bin/xdg-open ]; then mv /usr/bin/xdg-open /usr/bin/xdg-open.real; fi \
    && ln -sf /usr/local/bin/xdg-open /usr/bin/xdg-open \
    && ln -sf /usr/local/bin/xdg-open /bin/xdg-open \
    && if [ -x /usr/bin/gio ]; then mv /usr/bin/gio /usr/bin/gio.real; fi \
    && ln -sf /usr/local/bin/gio /usr/bin/gio \
    && if [ -x /usr/bin/gnome-open ]; then mv /usr/bin/gnome-open /usr/bin/gnome-open.real; fi \
    && if [ -x /usr/bin/gnome-open.real ]; then ln -sf /usr/local/bin/xdg-open /usr/bin/gnome-open; fi \
    # Wrap /usr/bin/chromium so CLI tools that exec chromium with a URL get routed
    # through xdg-open, while the browser block (which passes --no-sandbox etc.) still
    # reaches the real binary.
    && if [ -x /usr/bin/chromium ]; then mv /usr/bin/chromium /usr/bin/chromium.real; fi \
    && ln -sf /usr/local/bin/chromium-wrapper /usr/bin/chromium

# Create non-root user for sandbox operations
RUN useradd -m -s /bin/bash sandbox

# Create workspace with group-write + setgid so all pty-NNN users (GID=sandbox)
# can read/write the shared workspace. setgid ensures new files inherit sandbox
# group, keeping the directory self-consistent across multiple PTY UIDs.
# Mode 2775: owner=rwx, group=rwx, others=r-x, setgid bit set.
# (777 is intentionally avoided; the sandbox group is the write boundary.)
RUN mkdir -p /workspace \
    && chown sandbox:sandbox /workspace \
    && chmod 2775 /workspace

# Create PTY UID pool: 100 unprivileged users (pty-000…pty-099, UIDs 2000–2099).
# All are members of the "sandbox" group so they can access group-writable workspace files.
# These are created at build time so there is zero runtime cost for PTY user allocation.
# The iptables range rule targets UIDs 2000–2099; any change here must match main.go.
RUN for i in $(seq 0 99); do \
        useradd --system --no-create-home --no-user-group \
                --uid $((2000 + $i)) \
                --gid sandbox \
                $(printf 'pty-%03d' $i); \
    done

# Dedicated unprivileged user for the dashboard browser stack (Xvfb, x11vnc,
# websockify, Chromium) — see internal/browser. Outside the pool UID range and
# NOT in the sandbox group, so agents can't write its profile or home, and
# iptables can block pool UIDs from its ports (6100-6299). Never run it as root:
# root Chromium + an open DevTools port was a root escalation for any agent.
RUN groupadd --system --gid 1990 orcabot-browser \
    && useradd --system --uid 1990 --gid 1990 --create-home \
               --home-dir /home/orcabot-browser --shell /usr/sbin/nologin orcabot-browser \
    && chmod 700 /home/orcabot-browser \
    && mkdir -p /tmp/.X11-unix && chmod 1777 /tmp/.X11-unix

# REVISION: browser-vnc-user-v1-split
# The display side of the browser stack (Xvfb, x11vnc, websockify) runs as a
# second user, so Chromium (orcabot-browser) runs none of it: iptables rejects
# every connection from orcabot-browser to 6100-6299, so a page in one
# dashboard can't open another dashboard's noVNC/x11vnc/DevTools.
RUN groupadd --system --gid 1991 orcabot-vnc \
    && useradd --system --uid 1991 --gid 1991 --create-home \
               --home-dir /home/orcabot-vnc --shell /usr/sbin/nologin orcabot-vnc \
    && chmod 700 /home/orcabot-vnc

# REVISION: agent-link-v1-device-client
# Agent blocks: the per-dashboard client that talks to outside AI agents (Grok Bot,
# Muse, Dots, ...) as the dashboard owner's linked device (internal/agentlink). It
# holds that device's keys, so it runs as its own user, outside the pool range and
# the sandbox group, with its state in a root-owned parent, never in /workspace.
# The client is the agent hub's `siren-stdio` (MLS over JSON lines). Pass
# AGENT_LINK_URL (+ AGENT_LINK_SHA256) to bake it in; without it, Agent blocks say
# the link isn't available and nothing else changes.
ARG AGENT_LINK_URL=
ARG AGENT_LINK_SHA256=
RUN groupadd --system --gid 1992 orcabot-agentlink \
    && useradd --system --uid 1992 --gid 1992 --no-create-home \
               --home-dir /var/lib/orcabot/agent-link --shell /usr/sbin/nologin orcabot-agentlink \
    && mkdir -p /var/lib/orcabot/agent-link && chmod 755 /var/lib/orcabot \
    && chown root:root /var/lib/orcabot/agent-link && chmod 711 /var/lib/orcabot/agent-link \
    && if [ -n "$AGENT_LINK_URL" ]; then \
         curl -fsSL "$AGENT_LINK_URL" -o /usr/local/bin/orcabot-agent-link \
         && { [ -z "$AGENT_LINK_SHA256" ] || echo "$AGENT_LINK_SHA256  /usr/local/bin/orcabot-agent-link" | sha256sum -c -; } \
         && chmod 755 /usr/local/bin/orcabot-agent-link; \
       fi

# Set umask 0002 for all PTY shell sessions.
# Without this, files created by pty-000 land at 0644/0755 (umask 0022) so
# pty-001 can read them but not modify them — breaking the shared-workspace model.
# umask 0002 → new files 0664, new dirs 0775; combined with the setgid /workspace
# (GID=sandbox propagated to all new entries) every pty-NNN can read and write
# files created by any other pty-NNN in the same sandbox VM.
#
# /etc/profile.d/ is sourced by login shells (bash, sh, dash).
# /etc/bash.bashrc covers interactive non-login bash.
# /etc/zsh/zshrc covers interactive zsh sessions.
RUN echo 'umask 0002' > /etc/profile.d/orcabot-umask.sh \
    && chmod 644 /etc/profile.d/orcabot-umask.sh \
    && echo 'umask 0002' >> /etc/bash.bashrc \
    && mkdir -p /etc/zsh && echo 'umask 0002' >> /etc/zsh/zshrc

# Set up environment
ENV HOME=/home/sandbox
ENV TERM=xterm-256color
ENV PATH="/home/sandbox/.local/bin:${PATH}"

# Copy Go binaries from builder
COPY --from=builder /build/orcabot-server /usr/local/bin/orcabot-server
COPY --from=builder /build/browser-ctl /usr/local/bin/browser-ctl
COPY --from=builder /build/mcp-bridge /usr/local/bin/mcp-bridge
COPY --from=builder /build/orcabot-guest-timesync /usr/local/bin/orcabot-guest-timesync

# uv (fast Python package manager) — baked in so benchmark harnesses
# (e.g. slop-code-bench `uv sync`) can build a venv without a network install.
# PINNED by digest (audit F7; was :latest). Resolve a newer one with:
#   curl -sI -H 'Accept: application/vnd.oci.image.index.v1+json' https://ghcr.io/v2/astral-sh/uv/manifests/<tag>
COPY --from=ghcr.io/astral-sh/uv@sha256:63f073253f2826c7776cfd6072c08003422c4ada0ed87c7edc734ad2358f2c7f /uv /uvx /usr/local/bin/

# Force the CURRENT chromium (placed late so this cache-bust only re-runs this cheap
# layer, not the heavy npm/agent installs above). The base apt layer is Docker-cached
# and pins whatever chromium was current when it was first built — and 150.0.7871.46
# is BROKEN: it IMMEDIATE_CRASHes (SIGTRAP) on launch, so the browser block never
# reaches ready ("Browser failed to start"). Fixed in 150.0.7871.100. This re-reads
# the mirror and upgrades to the current build; CHROMIUM_CACHEBUST (a timestamp from
# build-images.sh) makes the layer re-run every build instead of caching stale.
ARG CHROMIUM_CACHEBUST=0
# Floor, not a pin: 150.0.7871.46 crashes on launch (see above), .100 fixes it.
# limits-ok: a Chromium version string, not a numeric limit
ARG CHROMIUM_MIN_VERSION=150.0.7871.100
RUN echo "chromium-refresh ${CHROMIUM_CACHEBUST}" \
    && apt-get update \
    # pin-exempt: security-update layer; CHROMIUM_MIN_VERSION below fails the build on a regression
    && apt-get install -y --no-install-recommends --only-upgrade chromium \
    && rm -rf /var/lib/apt/lists/* \
    && (chromium.real --version 2>/dev/null || chromium --version) \
    && dpkg --compare-versions "$(dpkg-query -W -f='${Version}' chromium)" ge "${CHROMIUM_MIN_VERSION}"

# REVISION: chromium-policies-v1-no-component-downloads
# Managed Chromium policies (root-owned, so agents can't change them). Chromium 155
# still fetches the on-device AI "Model Manifest" component from edgedl.me.gvt1.com
# at startup despite --disable-component-update, which surfaced as an unexplained
# egress approval prompt; only ComponentUpdatesEnabled=false stops it (verified with
# a net-log probe). GenAILocalFoundationalModelSettings=1 also keeps a page calling
# the on-device AI APIs from triggering the multi-GB model download.
COPY docker/chromium-policies.json /etc/chromium/policies/managed/orcabot.json

# Working directory
WORKDIR /workspace

# Expose HTTP/WebSocket port
EXPOSE 8080

# Health check for container orchestration
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -f http://127.0.0.1:8080/health || exit 1

# Run as root (needed for PTY creation and process management)
# The sandbox user is used for spawned shell processes, not the server itself
# NOTE: Consider using capability-based approach (CAP_SYS_PTRACE, CAP_SETUID) in future
USER root

# Run under tini as PID 1 so orphaned processes are reaped.
#
# Chromium forks a tree (zygote, renderers, GPU, crashpad) that are grandchildren
# of the server. When their parent is killed at session teardown they are
# reparented to PID 1, and PID 1 was the Go server, which has no SIGCHLD reaper —
# so they accumulated as zombies, one batch per browser session. Measured: 500
# zombies / 519 PIDs after ~35 dashboards, all with PPID 1. That leaks PID slots
# until the container cannot fork.
#
# A blanket wait4(-1) reaper inside the server is NOT the fix: internal/pty
# relies on cmd.Wait() reaping its own children to recycle pool slots, and a
# competing reaper would steal those exit statuses. tini reaps only what gets
# reparented to it, leaving the server's direct children alone.
ENTRYPOINT ["/usr/bin/tini", "--"]

# Start the Go server
CMD ["/usr/local/bin/orcabot-server"]
