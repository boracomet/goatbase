// Command devserver runs only the gateway with Realtime behind it, for the
// compatibility tests.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	_ "net/http/pprof"
	"os/signal"
	"runtime/debug"
	"syscall"

	"goatbase/internal/config"
	"goatbase/internal/gateway"
	"goatbase/internal/jwt"
	"goatbase/internal/realtime"
)

func main() {
	envFile := flag.String("env", ".env", "configuration file")
	pprof := flag.String("pprof", "", "address for net/http/pprof")
	flag.Parse()
	debug.SetGCPercent(50) // like cmd/goatbase
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load(*envFile)
	if err != nil {
		log.Fatal(err)
	}
	v, err := jwt.New(cfg.JWTSecret, cfg.JWTJWKS)
	if err != nil {
		log.Fatal(err)
	}
	rt, err := realtime.New(ctx, cfg, v)
	if err != nil {
		log.Fatal(err)
	}
	if *pprof != "" {
		go http.ListenAndServe(*pprof, nil)
	}
	srv := &http.Server{Addr: cfg.Listen, Handler: gateway.New(cfg, gateway.Services{Realtime: rt})}
	go func() { <-ctx.Done(); srv.Close() }()
	log.Println("listening on", cfg.Listen)
	log.Println(srv.ListenAndServe())
}
