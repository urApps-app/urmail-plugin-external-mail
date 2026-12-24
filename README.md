# urMail External Mail Sync Plugin (`external-mail`)

Version 4.3.4 · Verify compatibility with urMail v2.16.0 native client host context and align signing toolchain. Existing mailbox settings and sync cursors are unchanged. No manual upgrade steps are required.

Official urMail WASM plugin (`.urplug`) for connecting and synchronizing external mailboxes via Gmail API, Microsoft Graph API, and generic IMAP/SMTP with BYO OAuth, periodic incremental sync, unified inbox aggregation, and MCP tool exposure.

Current version: **4.3.4**

Version 4.3.2 updates compatibility metadata for urMail 2.13.0. Administrator settings are still read through `GET /api/plugin/v1/self/config`. Configuration writes remain in the host console, which now checks the version of the loaded configuration. Existing provider cursors and account settings keep their format.

Version 4.3.1 requires paged KV and conditional publication from urMail 2.12.0. Each committed folder manifest binds checksummed blocks to a provider position. Initial synchronization rebuilds the configured window in bounded read-only batches. Legacy snapshots remain available for rollback. Pause automatic processing by disabling the account. After an older writer has run, rebuild before reusing its cursor.

Before 1.3.2, cache keys used an account ID without a mailbox ID. Version 4.3.1 skips those body, raw message and index keys during configuration refresh without reading their values, extending their TTL or associating them with a mailbox. Scoped indexes can still be trimmed, including folders containing colons. A missing account match alone does not establish that data can be deleted. An explicit full data purge on uninstall still removes all plugin data.

Configuration refresh starts retention maintenance with at most one scoped value. Each scheduled sync then resumes up to ten values before ordinary mailbox synchronization, subject to a soft time budget. A durable checkpoint records the last completed key. Interrupted workers relinquish their lease within 65 seconds. Changing only the index cap does not restart body expiration. Retries use the remaining time from the same policy start, with a one-second minimum for overdue values. Reloading a completed policy does not renew the cache. The host does not expose previous expiry timestamps, so applying a new body TTL can change an earlier deadline.

Account removal fences sync writes and resumes cache cleanup during ticks. Denied source access is rechecked after six hours or on manual synchronization. A temporary outage uses a shorter delay.

## Contract

| Item | Value |
| --- | --- |
| `compatibility.host_abi` | `^3.1.0` |
| `compatibility.urmail_version` | `>=2.12.0 <3.0.0` |
| `compatibility.tested_up_to` | `2.13.0` |
| `compatibility.ui_contract` | `2` |
| Host capabilities | `core:api@1`, `core:kv@1`, `net:http@1`, `net:imap_smtp@1` |
| Outbound hosts (`allowed_hosts`) | `*` — IMAP/SMTP hosts are user supplied, so the admin must approve the effective hosts; Gmail/Graph traffic only targets `gmail.googleapis.com`, `oauth2.googleapis.com`, `graph.microsoft.com`, `login.microsoftonline.com` |
| Backend hooks | none (no hook can block or alter core mail flow) |
| Mail source | `source.mail@1`, provider ID `external-mail` |
| MCP tools | `mcp.tool@1` (`on_mcp_tool`, scope `mcp.tool:expose`): `list_accounts` (`read`), `list_messages` (`read`), `read_message` (`read`), `send_message` (`write`), `delete_message` (`destructive`) |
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

### MCP tools (`mcp.tool@1`)

When enabled for a member mailbox with `mcp.tool:expose` and `source.mail:*` consent, `external-mail` exposes the following tools to `urmail-mcp` through the core `core:app_tools@1` broker:

| Tool | Risk | Description |
| --- | --- | --- |
| `external-mail.list_accounts` | `read` | List linked external mail accounts for the current mailbox |
| `external-mail.list_messages` | `read` | List or search messages in a linked external account folder |
| `external-mail.read_message` | `read` | Read full headers, body, and attachment metadata for a message |
| `external-mail.send_message` | `write` | Send an email from a linked external account |
| `external-mail.delete_message` | `destructive` | Delete or move to trash one or more messages in a linked external account |

## Requirements

- Go 1.26+ (see `go.mod`)
- `urmailctl` (defaults to `../../urmail/bin/urmailctl`)
- Ed25519 signing key (defaults to `~/.urmail/official-signing.key`)

## Development

```bash
# Run unit tests (with race detector) and WASM build/manifest/i18n checks
go test -count=1 -race -v ./...

# Vet WASM target
GOOS=wasip1 GOARCH=wasm go vet ./...

# Build plugin.wasm (GOOS=wasip1 GOARCH=wasm)
make build

# Package and sign dist/external-mail.urplug
make pack

# Remove build artifacts
make clean
```

## License

AGPL-3.0 — see [LICENSE](LICENSE).
