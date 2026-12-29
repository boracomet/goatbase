# Contributing to GoatBase

You are free to open a pull request. No need to ask first for a fix, a test, a better sentence in the documentation or a small feature. For something large, open an issue so that we can agree on the way before you spend a weekend on it.

## Start

You need Go (the version in `go.mod`). For SQLite mode that is all:

```sh
git clone https://github.com/boracomet/goatbase.git && cd goatbase
go run ./cmd/goatbase init
go run ./cmd/goatbase
```

For PostgreSQL mode, run the database with `docker/setup.sh` and point `POSTGRES_HOST` in `.env` to it.

## Before you open a pull request

```sh
gofmt -l cmd internal bench     # prints nothing
go vet ./...
go test ./...
```

- Behave like Supabase does. If you are not sure how that is, `compat/` shows how we compare the two.
- A change to keys, sessions or policies needs a test that tries to get around it.
- Do not add a dependency for a few lines of code. No cgo.
- Text in the program is English, short and plain.
- Copy code only from projects whose licence allows it, and add them to `NOTICE`.

[PLAN.md](PLAN.md) explains the structure and lists where help is most useful.

## Security problems

Please do not write the details in a public issue. Open one that only asks for a private contact.

Your contribution is under the [Apache License 2.0](LICENSE), like the rest of the project.
