# Changes

## Unreleased

- Dialogs and the command palette of the dashboard no longer fill the whole width.
- Realtime inspector: the status no longer replaces the logo.
- SQL editor: the choice of chart axes is readable, and small charts name every bar.

## 0.1.0

First release.

- Auth, REST, storage, realtime and the dashboard of self-hosted Supabase in one Go program, on PostgreSQL or SQLite.
- `goatbase init`: a server from one file, without Docker.
- Command line and terminal interface for users, passwords, API keys, SQL and logs.
- `goatbase update` installs a new release from GitHub.
- MCP server at `/mcp`, with a read-only mode.
- `SUPABASE_PUBLIC_URL`, `SUPABASE_PUBLISHABLE_KEY` and `SUPABASE_SECRET_KEY` in `.env` are now `GOATBASE_…`. The old names still work, and `update.sh` renames them.
