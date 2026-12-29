<p align="center"><a href="https://boracomet.github.io/goatbase/"><img src="site/img/og.png" width="820" alt="GoatBase: a 1:1 Supabase clone in Go. A gopher with goat horns stands on a mountain peak."></a></p>

# GoatBase

**A 1:1 clone of self-hosted Supabase, written in Go. High performance, one program, PostgreSQL plus SQLite support.**

Same API, same dashboard, same `.env` file, same client libraries. Where the official setup starts eleven containers, GoatBase starts two: one Go program and PostgreSQL. With SQLite it is a single file.

[Website](https://boracomet.github.io/goatbase/) · [Documentation](https://boracomet.github.io/goatbase/docs/) · [Releases](https://github.com/boracomet/goatbase/releases) · [Contributing](CONTRIBUTING.md)

## Quick start

**SQLite, one file.** Pick `linux`, `darwin` (macOS) or `windows`, and `amd64` or `arm64`:

```sh
curl -L https://github.com/boracomet/goatbase/releases/latest/download/goatbase_darwin_arm64.tar.gz | tar xz
./goatbase init      # writes .env with new keys and prints the password
./goatbase           # http://localhost:8000
```

**PostgreSQL, with Docker.** You need Docker with Compose, `git` and `openssl`:

```sh
git clone https://github.com/boracomet/goatbase.git && cd goatbase
sh docker/setup.sh          # creates goatbase-project, the keys and the image
cd goatbase-project
sh run.sh start
sh run.sh secrets           # dashboard password and API keys
```

Then use the client you already use:

```js
import { createClient } from '@supabase/supabase-js'
const goatbase = createClient('http://localhost:8000', 'sb_publishable_…')
```

## What is in it

| | PostgreSQL | SQLite |
|---|:---:|:---:|
| Dashboard: tables, SQL, policies, users, files, logs, AI assistant | ✓ | ✓ |
| Auth with email and password, magic links, anonymous users | ✓ | ✓ |
| Social login, SAML, phone, MFA | ✓ | |
| REST API with row level security | ✓ | ✓ |
| Database functions, GraphQL, extensions, roles | ✓ | |
| Storage with signed links and image resizing | ✓ | ✓ |
| Resumable uploads, S3 protocol | ✓ | |
| Realtime: changes, broadcast, presence | ✓ | ✓ |
| Edge Functions, in the official runtime beside GoatBase | ✓ | |
| MCP server for AI tools | ✓ | ✓ |
| Import of a whole Supabase project, migrations | ✓ | |

## Dashboard

Real screens with example data. Select one to see it large.

<table>
<tr><td width="50%" valign="top"><a href="site/img/dash/table-editor.webp"><img src="site/img/dash/table-editor.webp" alt="The table editor with a list of mountain huts"></a><br><b>Table editor.</b> Browse, filter and edit rows. Change columns and types without writing SQL.</td><td width="50%" valign="top"><a href="site/img/dash/dark.webp"><img src="site/img/dash/dark.webp" alt="The table editor in the dark theme with bookings"></a><br><b>Dark theme.</b> Every screen has one. Links between tables are one click away.</td></tr>
<tr><td width="50%" valign="top"><a href="site/img/dash/sql-editor.webp"><img src="site/img/dash/sql-editor.webp" alt="A query in the SQL editor with a bar chart of its result"></a><br><b>SQL editor.</b> Run a query, save it, export it, or turn the result into a chart.</td><td width="50%" valign="top"><a href="site/img/dash/schema.webp"><img src="site/img/dash/schema.webp" alt="Five tables and the links between them"></a><br><b>Schema visualizer.</b> See your tables and how they connect. Copy the whole schema as SQL.</td></tr>
<tr><td width="50%" valign="top"><a href="site/img/dash/policies.webp"><img src="site/img/dash/policies.webp" alt="Policies of the bookings, guides and huts tables"></a><br><b>Row level security.</b> Read and write the rules that decide who sees which row.</td><td width="50%" valign="top"><a href="site/img/dash/users.webp"><img src="site/img/dash/users.webp" alt="A list of 16 example users"></a><br><b>Users.</b> Add, search, ban and delete users, or send them a new password link.</td></tr>
<tr><td width="50%" valign="top"><a href="site/img/dash/storage.webp"><img src="site/img/dash/storage.webp" alt="A folder of pictures with a preview"></a><br><b>Files.</b> Buckets, folders and previews. Public or private.</td><td width="50%" valign="top"><a href="site/img/dash/realtime.webp"><img src="site/img/dash/realtime.webp" alt="Database changes on the left, one of them in detail on the right"></a><br><b>Realtime inspector.</b> Watch changes in the database arrive as they happen.</td></tr>
<tr><td width="50%" valign="top"><a href="site/img/dash/logs.webp"><img src="site/img/dash/logs.webp" alt="A bar chart of requests and the list of requests"></a><br><b>Logs.</b> Every request to the API, with errors marked. No extra service needed.</td><td width="50%" valign="top"><a href="site/img/dash/query-performance.webp"><img src="site/img/dash/query-performance.webp" alt="A table of queries with their time, calls and cache hit rate"></a><br><b>Query performance.</b> Find the slow query, with the numbers from PostgreSQL itself.</td></tr>
</table>

## GoatBase in 90 seconds

<a href="https://boracomet.github.io/goatbase/#film"><img src="site/img/film.jpg" width="720" alt="Watch the film: GoatBase answers 3.5 times as many reads as official Supabase"></a>

[Watch the film](https://boracomet.github.io/goatbase/#film), with sound.

## Benchmarks

Requests in one second with 32 at the same time, over HTTP and with row level security on. Higher is better.

| | GoatBase, PostgreSQL | Supabase | | GoatBase, SQLite |
|---|---:|---:|---:|---:|
| Read one row | **12,038** | 3,441 | 3.5× | 16,093 |
| List 20 rows | **9,846** | 3,354 | 2.9× | 12,029 |
| Insert a row | **8,363** | 3,046 | 2.7× | 2,258 |
| Download a file of 100 KB | **5,849** | 1,726 | 3.4× | 5,964 |
| Sign in | **137** | 121 | 1.1× | 142 |

Memory of all containers, in MiB. Lower is better:

| | GoatBase, PostgreSQL | Supabase | GoatBase, SQLite |
|---|---:|---:|---:|
| After the start | **127** | 1,167 | 26 |
| After the test | **223** | 1,453 | 58 |

Measured on 30 December 2026 on one Apple M2 Pro, with everything in Docker and the same PostgreSQL image. The official setup ran without its analytics. Its connection pool and Edge Functions are left out of the memory table, because they are optional in GoatBase. Sign in is slow on purpose everywhere: it checks a bcrypt hash. SQLite writes one row at a time. The program and the steps are in [bench](bench/README.md); numbers on your computer will differ.

## Manage it from the terminal

```sh
goatbase tui                             # everything on a full screen
goatbase status
goatbase users add ada@example.com       # also: password, ban, unban, delete
goatbase password                        # reset the dashboard password
goatbase keys rotate
goatbase sql "select count(*) from auth.users"
goatbase logs -f
goatbase update                          # install the newest release from GitHub
```

In a Docker project, use `sh run.sh tui` and `sh run.sh cli users`. `sh update.sh` updates it.

<img src="site/img/tui.png" width="720" alt="The users tab of the terminal interface">

## AI tools

GoatBase has its own MCP server, with a read-only mode:

```sh
claude mcp add --transport http goatbase "http://localhost:8000/mcp?read_only=true" \
  --header "Authorization: Bearer <your secret key>"
```

## Move from Supabase

```sh
export SOURCE_DB_URL='postgresql://postgres.<project>:<password>@<region>.pooler.supabase.com:5432/postgres'
export SOURCE_API_URL='https://<project>.supabase.co'
export SOURCE_SERVICE_KEY='<service_role key>'
sh run.sh import
```

The source is only read. Schema, data, users with their passwords, policies, cron jobs and files come along. This was tested with a self-hosted project, not yet with a cloud project. [Details](https://boracomet.github.io/goatbase/docs/#import), [migrations](https://boracomet.github.io/goatbase/docs/#migrations), [known differences](https://boracomet.github.io/goatbase/docs/#differences).

## Build it with us

Pull requests are welcome, small ones too. [CONTRIBUTING.md](CONTRIBUTING.md) tells how to start and what would help most.

```sh
go run ./cmd/goatbase -env .env
go test ./...
```

## Licence

[Apache License 2.0](LICENSE). GoatBase contains and derives from other open source work, listed in [NOTICE](NOTICE).

GoatBase is an independent project. It is not made, sponsored or endorsed by Supabase. "Supabase" is a trademark of Supabase, Inc. and only says what GoatBase is compatible with. The Go gopher was designed by [Renée French](https://reneefrench.blogspot.com/) and is licensed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/); the GoatBase mascot is based on it.
