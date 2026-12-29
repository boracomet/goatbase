//go:build compat

// Command server runs only storage behind the gateway, for the comparison
// tests: go run -tags compat ./compat/storage/server -env .env
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os/signal"
	"syscall"

	"gobibase/internal/config"
	"gobibase/internal/gateway"
	"gobibase/internal/jwt"
	"gobibase/internal/storage"
)

func main() {
	env := flag.String("env", ".env", "configuration file")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load(*env)
	if err != nil {
		log.Fatal(err)
	}
	v, err := jwt.New(cfg.JWTSecret, cfg.JWTJWKS)
	if err != nil {
		log.Fatal(err)
	}
	h, err := storage.New(ctx, cfg, v)
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: cfg.Listen, Handler: gateway.New(cfg, gateway.Services{Storage: h})}
	go func() { <-ctx.Done(); srv.Close() }()
	log.Print("ready on ", cfg.Listen)
	log.Print(srv.ListenAndServe())
}
