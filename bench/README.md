# Benchmark

`main.go` uses a server over HTTP, as an app does. It knows nothing about GoatBase, so it measures an official Supabase just the same. It makes 10 users with 1,000 rows each, runs five tests for a few seconds each, three times, and prints the middle result of each test. It removes what it made afterwards.

## Results of 30 December 2026

Requests in one second:

| | GoatBase, PostgreSQL | Supabase | | GoatBase, SQLite |
|---|---:|---:|---:|---:|
| Read one row | **12,038** | 3,441 | 3.5× | 16,093 |
| List 20 rows | **9,846** | 3,354 | 2.9× | 12,029 |
| Insert a row | **8,363** | 3,046 | 2.7× | 2,258 |
| Download a file of 100 KB | **5,849** | 1,726 | 3.4× | 5,964 |
| Sign in | **137** | 121 | 1.1× | 142 |

99 of 100 requests were answered within this many milliseconds:

| | GoatBase, PostgreSQL | Supabase | GoatBase, SQLite |
|---|---:|---:|---:|
| Read one row | 6.3 | 24.5 | 5.7 |
| List 20 rows | 7.2 | 20.4 | 7.6 |
| Insert a row | 7.6 | 27.6 | 63.2 |
| Download a file of 100 KB | 14.1 | 27.6 | 12.2 |
| Sign in | 404.2 | 518 | 568.0 |

Memory of all containers, in MiB:

| | GoatBase, PostgreSQL | Supabase | GoatBase, SQLite |
|---|---:|---:|---:|
| After the start | **127** | 1,167 | 26 |
| After the test | **223** | 1,453 | 58 |

## How they were made

- Apple M2 Pro, Docker Desktop with 12 CPUs and 7.7 GB. A small idle GoatBase of another project ran beside all three.
- One setup at a time, 32 requests at the same time, 3 rounds of 3 seconds for each test. The benchmark ran in a container on the network of the setup and talked to its gateway.
- Both PostgreSQL setups: `supabase/postgres:17.6.1.136` with its own settings, files in a Docker volume.
- Official Supabase: the Docker setup of December 2026, all default services. Its memory is counted without the connection pool and Edge Functions (299 MiB together after the test), because GoatBase starts neither unless you ask.
- A laptop is not a server, and three short rounds are not a study. Look at the size of the difference, not at the last digit.

## Run it

Create the table. On PostgreSQL also run the last line:

```sql
create table bench_items (id int8 primary key, user_id uuid not null, title text, done boolean default false, created_at timestamptz default now());
create index bench_items_user on bench_items (user_id, id);
alter table bench_items enable row level security;
create policy bench_own on bench_items for all to authenticated
  using ((select auth.uid()) = user_id) with check ((select auth.uid()) = user_id);
grant select, insert, update, delete on bench_items to authenticated, service_role;
```

Then, with a project that you can lose:

```sh
go run ./bench -url http://localhost:8000 -anon <publishable key> -secret <secret key> -d 3s
```
