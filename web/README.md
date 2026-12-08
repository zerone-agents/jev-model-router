# Management UI

React/TypeScript application embedded in the Go binary at `/dashboard/`. `jev-router dashboard` opens it; `--no-open` returns the address. There is no separate production frontend process.

The UI reads status, models, the prompt and routing records. Only model descriptions and the prompt are editable. Provider setup, model mapping, capability changes and enabling/disabling models remain CLI operations. All business operations use existing management capabilities discovered from the running instance.

Settings credentials are exchanged once for a fixed 7-day HttpOnly cookie session. Refresh/reopen restores login; explicit disconnect revokes the request session and clears drafts and loaded data only after success or confirmed expiry. Remote use requires HTTPS and the configured public dashboard origin; see [session configuration](../docs/configuration.md#dashboard-sessions). Unknown write outcomes retain an identical request for explicit retry within 24 hours; conflicts preserve drafts for deliberate reconciliation. Routing records include best-effort metadata and an excerpt of at most 500 Unicode characters from the last user message after reminder filtering and whitespace normalization; see the [summary contract](../contracts/README.md#routing-record-pagination-and-retention). Text parts only; no tool payloads or image URLs. Timing covers model selection only, excluding generation. Existing records are not rewritten and may contain shorter or missing excerpts. The table uses numbered pages with totals and 10/20/50/100 rows per page (default 20); refresh returns to page one. Retention defaults to seven days and 100,000 records. These are not audit logs or complete conversation history.

## Development

Use Node 24 LTS and npm. Dependencies are locked in package-lock.json.

```sh
npm --prefix web ci
npm --prefix web run typecheck
npm --prefix web test
npm --prefix web run build
go build -o /tmp/jev-router ./cmd/jev-router
npm --prefix web exec -- playwright install chromium
npm --prefix web run test:e2e
```

Browser tests start their own Go instance with temporary SQLite and synthetic credentials; they never contact upstream generation or decision services. Routing-record tests submit invalid-model requests to the local inference API. Port 18763 must be free. For manual development, rebuild and restart the Go binary to serve the latest same-origin assets.

`dist/` is committed so a clean Go checkout builds without Node. Rebuild and commit assets with source changes; CI rebuilds and checks all changes, including new files. Do not edit generated files directly. Fonts are bundled locally; the Zerone logo is reused from the Zerone home-page project. Radix supplies dialog behavior, and Phosphor supplies navigation icons.
