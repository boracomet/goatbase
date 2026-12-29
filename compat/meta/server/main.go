//go:build compat

// Command server runs only the postgres-meta API behind the gateway, for the
// comparison tests: go run -tags compat ./compat/meta/server -env .env
//
// To answer from the database of the official stack, give its .env, set
// POSTGRES_HOST and POSTGRES_PORT to its pooler (session mode) and add the
// tenant to the role: -role postgres.your-tenant-id
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os/signal"
	"syscall"

	"gobibase/internal/config"
	"gobibase/internal/db"
	"gobibase/internal/gateway"
	"gobibase/internal/meta"
)

func main() {
	env := flag.String("env", ".env", "configuration file")
	role := flag.String("role", "postgres", "database role")
	listen := flag.String("listen", "127.0.0.1:8014", "address")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load(*env)
	if err != nil {
		log.Fatal(err)
	}
	pool, err := db.Open(ctx, cfg.DSN(*role, "gobibase meta"), 5)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	srv := &http.Server{Addr: *listen, Handler: gateway.New(cfg, gateway.Services{Meta: meta.New(pool, cfg)})}
	go func() { <-ctx.Done(); srv.Close() }()
	log.Print("ready on ", *listen)
	log.Print(srv.ListenAndServe())
}
