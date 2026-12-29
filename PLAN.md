# How GoatBase is built

GoatBase started on 29 December 2026 from one question: can self-hosted Supabase be written in Go and stay the same for apps and people? This page has the answer so far, the decisions behind it and what comes next.

## State

| Part | State |
|---|---|
| Auth, REST, storage, realtime, `/pg` | In Go. `compat/` compares them with the official servers |
| Dashboard | Go templates, including logs and the assistant |
| Install, update, import from Supabase, migrations | Done, in `docker/` and `internal/migrate` |
| SQLite mode | Server and dashboard work. The [documentation](https://boracomet.github.io/goatbase/docs/#sqlite) lists the limits |
| Command line, terminal interface, MCP, releases | Done |

Known differences are in the [documentation](https://boracomet.github.io/goatbase/docs/#differences).

## Decisions

1. **PostgreSQL stays PostgreSQL.** Row level security, `pg_graphql`, `pgvector`, Vault and `pg_cron` run inside the database, so PostgreSQL mode uses the `supabase/postgres` image as it is. Only this mode can be 1:1.
2. **Edge Functions stay in their official runtime.** They run on Deno and V8. No Go engine that we found promises full Deno support, so the runtime is an optional second container.
3. **The dashboard is rendered in Go.** Menus, lists, forms and settings come from Go templates. JavaScript stays where the browser needs it: the SQL editor (Monaco), the table grid, the schema map and charts.
4. **Same settings, same port, same scripts.** `docker/.env.example` has the names of the official setup, and `setup.sh` and `run.sh` work the same way.
5. **In SQLite mode GoatBase enforces the policies.** A policy that cannot be translated is refused. It never opens a table by accident.
6. **Own name, own logo.** The code we build on is open source, but the Supabase name and logo are trademarks.

Cloud features such as billing, organisations and branching are out of scope.

## Architecture

```
browser / client library ──► :8000  goatbase (one Go program, Gin)
                                     ├─ /              dashboard (basic auth)
                                     ├─ /mcp           tools for AI assistants
                                     ├─ /auth/v1       auth
                                     ├─ /rest/v1       data API
                                     ├─ /graphql/v1    passed on to pg_graphql
                                     ├─ /realtime/v1   WebSocket
                                     ├─ /storage/v1    files (disk or S3)
                                     └─ /functions/v1  ──► edge-runtime (optional)
                                     │
                                     ▼
                            supabase/postgres 17  or  a SQLite file
```

| Folder | What is in it |
|---|---|
| `cmd/goatbase` | Start of the program |
| `internal/gateway` | Keys, CORS, routing |
| `internal/gotrue` | The auth server, a changed copy of the original |
| `internal/rest`, `realtime`, `storage`, `meta` | The other services |
| `internal/lite` | SQLite mode: database, policies, auth |
| `internal/studio`, `web` | Dashboard, MCP, templates, styles and scripts |
| `internal/cli` | Commands and terminal interface |
| `internal/migrate`, `internal/release` | Import and migrations, updates |
| `compat` | Tests that send the same request to an official Supabase and to GoatBase |
| `bench` | [Benchmark](bench/README.md) |
| `docker` | Compose files, settings and scripts |
| `site` | Website and documentation |

## How we check that it is the same

- An official Supabase and GoatBase run side by side. The same request goes to both, and status, headers and body are compared.
- For policies in SQLite mode, random policies and requests are compared with PostgreSQL.
- Every screen is opened in a browser and its forms are used, in both modes.

## Next

Good places to help, most useful first:

1. Import from a real Supabase cloud project, and reports of what is missing.
2. SQLite mode: webhooks, cron, queues, vector search, social login and MFA.
3. A Logs Explorer and PostgreSQL logs.
4. A connection pool inside the program.
5. A way from SQLite to PostgreSQL.
