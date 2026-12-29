// Package gotrue embeds Supabase Auth (GoTrue, MIT licensed) as a library: the
// code below this folder is a fork of github.com/supabase/auth v2.201.0. Only
// this file is new; it replaces the original cmd package.
package gotrue

import (
	"context"
	"embed"
	"fmt"
	"net/http"
	"net/url"

	"github.com/gobuffalo/pop/v6"
	"github.com/gobuffalo/pop/v6/logging"
	"github.com/sirupsen/logrus"

	"gobibase/internal/gotrue/api"
	"gobibase/internal/gotrue/api/apilimiter"
	"gobibase/internal/gotrue/api/apiworker"
	"gobibase/internal/gotrue/conf"
	"gobibase/internal/gotrue/conf/confload"
	"gobibase/internal/gotrue/mailer/templatemailer"
	"gobibase/internal/gotrue/observability"
	"gobibase/internal/gotrue/storage"
	"gobibase/internal/gotrue/utilities"
)

//go:embed migrations/*
var migrations embed.FS

// Version is the GoTrue release this fork is based on.
const Version = "v2.201.0"

// Start migrates the auth schema and returns the Auth HTTP handler. The
// configuration comes from the GOTRUE_* environment, exactly like the original.
func Start(ctx context.Context) (http.Handler, *conf.GlobalConfiguration, error) {
	if utilities.Version == "" {
		utilities.Version = Version
	}
	cfg, err := confload.NewLoader().Startup("", "")
	if err != nil {
		return nil, nil, fmt.Errorf("auth configuration: %w", err)
	}
	if err := observability.ConfigureLogging(&cfg.Logging); err != nil {
		return nil, nil, err
	}
	if err := migrate(cfg); err != nil {
		return nil, nil, fmt.Errorf("auth migrations: %w", err)
	}
	db, err := storage.DialContext(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("auth database: %w", err)
	}
	db = db.WithContext(ctx)
	cache := templatemailer.NewCache()
	h := api.NewAPIWithVersion(cfg, db, utilities.Version,
		api.WithLimiter(apilimiter.New(cfg)),
		api.WithMailer(templatemailer.FromConfig(cfg, cache)))
	worker := apiworker.New(cfg, cache, db, logrus.WithField("component", "apiworker"))
	go func() {
		defer db.Close()
		if err := worker.Work(ctx); err != nil && ctx.Err() == nil {
			logrus.WithError(err).Error("auth worker stopped")
		}
		<-ctx.Done()
	}()
	return h, cfg, nil
}

func migrate(cfg *conf.GlobalConfiguration) error {
	u, err := url.Parse(cfg.DB.URL)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("application_name", "auth_migrations")
	u.RawQuery = q.Encode()
	pop.Debug = false
	pop.SetLogger(func(logging.Level, string, ...interface{}) {})
	db, err := pop.NewConnection(&pop.ConnectionDetails{
		Dialect: "postgres",
		URL:     u.String(),
		Options: map[string]string{
			"migration_table_name": "schema_migrations",
			"Namespace":            cfg.DB.Namespace,
		},
	})
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Open(); err != nil {
		return err
	}
	box, err := pop.NewMigrationBox(migrations, db)
	if err != nil {
		return err
	}
	box.SchemaPath = ""
	_, err = box.UpTo(0)
	return err
}
