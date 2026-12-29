package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"goatbase/internal/cli"
	"goatbase/internal/config"
	"goatbase/internal/migrate"
	"goatbase/internal/storage"

	"github.com/jackc/pgx/v5"
)

const usage = `Commands:
  goatbase                           start the server
` + cli.Usage + `

PostgreSQL only:
  goatbase migrate             apply the files in migrations or supabase/migrations
  goatbase migrate list        compare the files with the database
  goatbase migrate new <name>  create an empty migration
  goatbase import              copy a whole Supabase project into this one

Options of the server:`

func command(envFile string, args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	switch args[0] {
	case "migrate":
		return runMigrate(ctx, envFile, args[1:])
	case "import":
		return runImport(ctx, envFile, args[1:])
	}
	if ok, err := cli.Run(ctx, envFile, args); ok {
		return err
	}
	return fmt.Errorf("unknown command %q, see goatbase -help", args[0])
}

func loadPostgres(envFile string) (*config.Config, error) {
	cfg, err := config.Load(envFile)
	if err == nil && cfg.SQLite {
		err = errors.New("this command needs PostgreSQL, but GOATBASE_DB is sqlite")
	}
	return cfg, err
}

func runMigrate(ctx context.Context, envFile string, args []string) error {
	verb := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		verb, args = args[0], args[1:]
	}
	def := "supabase/migrations"
	if _, err := os.Stat("migrations"); err == nil {
		def = "migrations"
	}
	if d := os.Getenv("GOATBASE_DATA_DIR"); d != "" {
		if _, err := os.Stat(def); err != nil {
			def = filepath.Join(d, "migrations")
		}
	}
	f := flag.NewFlagSet("migrate", flag.ExitOnError)
	dir := f.String("dir", def, "directory with <timestamp>_<name>.sql files")
	dry := f.Bool("dry-run", false, "only print what would be applied")
	all := f.Bool("include-all", false, "also apply files older than the last applied migration")
	seed := f.String("seed", "", "seed file to run once after the migrations")
	db := f.String("db-url", "", "another database than the one in the configuration file")
	f.Parse(args)
	if verb == "new" {
		name := f.Arg(0)
		if name == "" || strings.ContainsAny(name, `/\`) {
			return errors.New("usage: goatbase migrate new <name>")
		}
		if err := os.MkdirAll(*dir, 0o755); err != nil {
			return err
		}
		file := filepath.Join(*dir, time.Now().UTC().Format("20060102150405")+"_"+strings.ReplaceAll(name, " ", "_")+".sql")
		out, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		fmt.Println("Created", file)
		return out.Close()
	}
	if verb != "" && verb != "list" && verb != "up" {
		return fmt.Errorf("unknown command: migrate %s", verb)
	}
	dsn := *db
	if dsn == "" {
		cfg, err := loadPostgres(envFile)
		if err != nil {
			return err
		}
		dsn = cfg.DSN("postgres", "goatbase_migrate")
	}
	files, err := migrate.Local(*dir, os.Stderr)
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	applied, err := migrate.Applied(ctx, conn)
	if err != nil {
		return err
	}
	if verb == "list" {
		fmt.Printf("  %-16s| %-16s| %s\n", "Local", "Database", "Name")
		have := map[string]string{}
		all := slices.Clone(applied)
		for _, x := range files {
			have[x.Version] = x.Name
			all = append(all, x.Version)
		}
		slices.Sort(all)
		for _, v := range slices.Compact(all) {
			l, r := v, v
			if _, ok := have[v]; !ok {
				l = ""
			}
			if !slices.Contains(applied, v) {
				r = ""
			}
			fmt.Printf("  %-16s| %-16s| %s\n", l, r, have[v])
		}
		return nil
	}
	todo, err := migrate.Pending(files, applied, *all)
	if err != nil {
		return err
	}
	if len(todo) == 0 {
		fmt.Println("The database is up to date.")
	}
	if *dry {
		for _, x := range todo {
			fmt.Println("Would apply", filepath.Base(x.Path))
		}
		return nil
	}
	if len(todo) > 0 || *seed != "" {
		if err := migrate.Prepare(ctx, conn); err != nil {
			return err
		}
	}
	for _, x := range todo {
		fmt.Printf("Applying migration %s...\n", filepath.Base(x.Path))
		if err := migrate.Apply(ctx, conn, x); err != nil {
			return err
		}
	}
	if *seed != "" {
		// The name the CLI records for the default seed file.
		name := filepath.ToSlash(filepath.Join("supabase", filepath.Base(*seed)))
		if err := migrate.Seed(ctx, conn, *seed, name, os.Stdout); err != nil {
			return err
		}
	}
	_, err = conn.Exec(ctx, `notify pgrst, 'reload schema'`)
	return err
}

func runImport(ctx context.Context, envFile string, args []string) error {
	f := flag.NewFlagSet("import", flag.ExitOnError)
	f.Usage = func() {
		fmt.Fprint(f.Output(), `Copies a Supabase project: roles, schema, data, users with their passwords,
policies, cron jobs, Vault secrets, migration history and Storage files.
The source is only read. Set these in the environment:

  SOURCE_DB_URL       connection string (direct, or session pooler on port 5432)
  SOURCE_API_URL      https://<project>.supabase.co, for the Storage files
  SOURCE_SERVICE_KEY  service_role or secret key, for the Storage files

`)
		f.PrintDefaults()
	}
	cron := f.Bool("run-cron", false, "start the cron jobs at once instead of importing them paused")
	force := f.Bool("force", false, "import although this GoatBase already has data")
	only := f.Bool("files-only", false, "copy only the Storage files, after an earlier import")
	f.Parse(args)
	cfg, err := loadPostgres(envFile)
	if err != nil {
		return err
	}
	dsn := cfg.DSN("postgres", "goatbase_import")
	source := os.Getenv("SOURCE_DB_URL")
	if source == "" && !*only {
		fmt.Print("Connection string of the Supabase database: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if source = strings.TrimSpace(line); source == "" {
			return errors.New("SOURCE_DB_URL is not set, see goatbase import -help")
		}
	}
	if !*only {
		if err := migrate.Import(ctx, migrate.Options{Source: source, Target: dsn, RunCron: *cron, Force: *force, Out: os.Stdout}); err != nil {
			return fmt.Errorf("nothing was imported: %w", err)
		}
	}
	api, key := os.Getenv("SOURCE_API_URL"), os.Getenv("SOURCE_SERVICE_KEY")
	if api == "" || key == "" {
		fmt.Println("\nStorage files were not copied: SOURCE_API_URL and SOURCE_SERVICE_KEY are not set.")
		if *only {
			return errors.New("both are needed for -files-only")
		}
	} else {
		fmt.Println("\nCopying Storage files...")
		if err := storage.ImportFiles(ctx, cfg, dsn, api, key, os.Stdout); err != nil {
			return err
		}
	}
	fmt.Print(`
Left to do by hand:
  - Edge Functions: copy supabase/functions into volumes/functions.
  - Sign-in providers, SMTP and email templates: set them in .env.
  - API keys are new. Clients need the new URL and keys; if the old project still
    uses its JWT secret, put it and its keys in .env and old keys keep working.
`)
	return nil
}
