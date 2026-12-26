# systemd templates (untested)

These files are templates. Nothing here is installed or started by the repo.

| File | Purpose |
|---|---|
| `orcabot-sandbox.service` | Sandbox server with `LoadCredential=`, no capabilities beyond `CAP_SETUID`/`CAP_SETGID`. |
| `orcabot-secret-broker.service` | Broker daemon: `SO_PEERCRED` uid check, per-uid credential allowlist. |
| `policy.example.json` | `{"<uid>": ["<credential name>"]}`; mode must be `0600`/`0640`. |

Check before installing: `systemd-analyze verify <unit>`; after starting, `systemctl show -p NoNewPrivileges,CapabilityBoundingSet <unit>`.
Build the broker with `go build -o /usr/local/bin/secret-broker ./cmd/secret-broker` (from `sandbox/`).
Pool UIDs (2000-2099) are not in any policy, so PTY children cannot read a credential through the broker unless a uid is added on purpose.
