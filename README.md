# urMail External Mail Sync Plugin (`external-mail`)

Official urMail WASM plugin (`.urplug`) for connecting and synchronizing external mailboxes via Gmail API, Microsoft Graph API, and generic IMAP/SMTP with BYO OAuth, periodic incremental sync, and unified inbox aggregation.

Current version: **4.0.0**

## Contract

| Item | Value |
| --- | --- |
| `compatibility.ui_contract` | `2` |
| Host capabilities | `core:api@1`, `core:kv@1`, `net:http@1`, `net:imap_smtp@1` |
| Outbound hosts (`allowed_hosts`) | `*` — IMAP/SMTP hosts are user supplied, so the admin must approve the effective hosts; Gmail/Graph traffic only targets `gmail.googleapis.com`, `oauth2.googleapis.com`, `graph.microsoft.com`, `login.microsoftonline.com` |
| Backend hooks | none (no hook can block or alter core mail flow) |
| Mail source | `source.mail@1`, provider ID `external-mail` |
| Account management | Settings and the app directory open the same sandboxed `ui/accounts.html` using the host bridge. Existing account IDs, credential storage and callback URLs are retained. |
| Ticks / actions | `sync_external_mail` (every 5m), `sync_now`; source read consent is checked before synchronization. |

### Mail source operations

The host supplies the authenticated mailbox ID in each request envelope. The selected account must belong to that mailbox. Accounts are listed with `accounts`. Pass the opaque `account_id` to all other operations.

| Operation | Payload | Delegated scope |
| --- | --- | --- |
| `folders` | Account ID | `source.mail:read` |
| `list` | Folder, optional search `q`, page `limit` and opaque `cursor`. Pass `next_cursor` back to the same account and folder. | `source.mail:read` |
| `read`, `attachment` | Provider-native `message_id`, plus `part_id` for attachments | `source.mail:read` |
| `mark_read`, `mark_starred`, `delete` | Array of native message `ids` and a boolean `read` or `starred` when applicable | `source.mail:write` |
| `send` | Recipients in `to`, optional `cc` and `bcc`, `subject`, `text_body` or `html_body`; attachments use `content_b64` | `source.mail:send` |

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
