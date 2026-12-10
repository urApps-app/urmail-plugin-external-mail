# urMail External Mail Sync Plugin (`external-mail`)

Official urMail WASM plugin (`.urplug`) for connecting and synchronizing external mailboxes via Gmail API, Microsoft Graph API, and generic IMAP/SMTP with BYO OAuth, periodic incremental sync, and unified inbox aggregation.

Current version: **3.1.0**

## Contract

| Item | Value |
| --- | --- |
| `compatibility.ui_contract` | `1` |
| Host capabilities | `core:api@1`, `core:kv@1`, `net:http@1`, `net:imap_smtp@1` |
| Outbound hosts (`allowed_hosts`) | `*` — IMAP/SMTP hosts are user supplied, so the admin must approve the effective hosts; Gmail/Graph traffic only targets `gmail.googleapis.com`, `oauth2.googleapis.com`, `graph.microsoft.com`, `login.microsoftonline.com` |
| Backend hooks | none (no hook can block or alter core mail flow) |
| Routes / scopes / events | none; all traffic arrives through the authenticated core bridge (mailbox identity comes from the core, never from browser headers) |
| Ticks / actions | `sync_external_mail` (every 5m), `sync_now` |
| Frontend runtime keys | `react`, `react/jsx-runtime`, `@urmail/ui` (via `globalThis.__URMAIL_RUNTIME__`) |
| Frontend hook namespace | `plugin:external-mail` (scoped `ctx.hooks` / `ctx.regions` only) |
| CSS variables | `--um-border`, `--um-ink`, `--um-ink-secondary`, `--um-row-hover`, `--um-row-selected` |

## Requirements

- Go 1.26+ (see `go.mod`)
- `urmailctl` (defaults to `../../urmail/bin/urmailctl`)
- Ed25519 signing key (defaults to `~/.urmail/official-signing.key`)

## Development

```bash
# Run unit tests and WASM build/manifest/i18n checks
make test

# Build plugin.wasm (GOOS=wasip1 GOARCH=wasm)
make build

# Package and sign dist/external-mail.urplug
make pack

# Remove build artifacts
make clean
```

## License

AGPL-3.0 — see [LICENSE](LICENSE).
