// Gobibase is a Supabase-compatible backend in one Go program.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"gobibase/internal/config"
	"gobibase/internal/db"
	"gobibase/internal/gateway"
	"gobibase/internal/gotrue"
	"gobibase/internal/jwt"
	"gobibase/internal/lite"
	"gobibase/internal/logs"
	"gobibase/internal/meta"
	"gobibase/internal/realtime"
	"gobibase/internal/rest"
	"gobibase/internal/storage"
	"gobibase/internal/studio"
)

var version = "dev"

func main() {
	envFile := flag.String("env", ".env", "configuration file, same format as Supabase's docker/.env")
	health := flag.Bool("health", false, "check a running instance and exit")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Usage = func() { fmt.Fprintln(flag.CommandLine.Output(), usage); flag.PrintDefaults() }
	flag.Parse()
	if flag.NArg() > 0 {
		if err := command(*envFile, flag.Args()); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
		return
	}
	if *showVersion {
		fmt.Println("gobibase", version)
		return
	}
	if err := run(*envFile, *health); err != nil {
		slog.Error("gobibase stopped", "error", err)
		os.Exit(1)
	}
}

func run(envFile string, health bool) error {
	cfg, err := config.Load(envFile)
	if err != nil {
		return err
	}
	if health {
		return check(cfg)
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50) // a small idle heap matters more than GC time here
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if cfg.SQLite {
		return runLite(ctx, cfg)
	}

	admin, err := db.Open(ctx, cfg.DSN("postgres", "gobibase_studio"), 5)
	if err != nil {
		return err
	}
	defer admin.Close()
	if err := db.Wait(ctx, admin, time.Minute); err != nil {
		return err
	}
	verifier, err := jwt.New(cfg.JWTSecret, cfg.JWTJWKS)
	if err != nil {
		return err
	}
	cfg.ExportAuthEnv()

	s := gateway.Services{Logs: logs.New(cfg.LogSize)}
	if s.Auth, _, err = gotrue.Start(ctx); err != nil {
		return err
	}
	if s.Storage, err = storage.New(ctx, cfg, verifier); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	if s.Realtime, err = realtime.New(ctx, cfg, verifier); err != nil {
		return fmt.Errorf("realtime: %w", err)
	}
	if s.Rest, err = rest.New(ctx, cfg, verifier); err != nil {
		return fmt.Errorf("rest: %w", err)
	}
	s.Studio = studio.New(cfg, admin, studio.Services{Auth: s.Auth, Storage: s.Storage, Rest: s.Rest, Logs: s.Logs})
	s.Meta = meta.New(admin, cfg)
	return serve(ctx, cfg, s)
}

// runLite is the mode without PostgreSQL.
func runLite(ctx context.Context, cfg *config.Config) error {
	verifier, err := jwt.New(cfg.JWTSecret, cfg.JWTJWKS)
	if err != nil {
		return err
	}
	l, err := lite.New(ctx, cfg, verifier)
	if err != nil {
		return err
	}
	defer l.Close()
	s := l.Services()
	s.Logs = logs.New(cfg.LogSize)
	s.Studio = studio.NewLite(cfg, l, studio.Services{Auth: s.Auth, Storage: s.Storage, Rest: s.Rest, Logs: s.Logs})
	return serve(ctx, cfg, s)
}

func serve(ctx context.Context, cfg *config.Config, s gateway.Services) error {
	srv := &http.Server{Addr: cfg.Listen, Handler: gateway.New(cfg, s), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	slog.Info("gobibase is ready", "address", cfg.Listen, "url", cfg.PublicURL)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func check(cfg *config.Config) error {
	addr := cfg.Listen
	if addr[0] == ':' {
		addr = "127.0.0.1" + addr
	}
	req, _ := http.NewRequest("GET", "http://"+addr+"/auth/v1/health", nil)
	req.Header.Set("apikey", cfg.AnonKey)
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("health check: %s", res.Status)
	}
	return nil
}
