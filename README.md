# urMail.cn External Mail Sync Plugin (`external-mail`)

Official urMail.cn WASM plugin (`.urplug`) for connecting and synchronizing external mailboxes via Gmail API, Microsoft Graph API, and generic IMAP/SMTP with BYO OAuth, periodic incremental sync, and unified inbox aggregation.

## Requirements

- Go 1.24+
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
