package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"loliaghproxy/internal/config"
	"loliaghproxy/internal/proxy"
)

func main() {
	path := flag.String("config", "config.yaml", "YAML configuration file")
	flag.Parse()
	cfg, err := config.Load(*path)
	if err != nil {
		log.Fatal(err)
	}
	if err := run(cfg); err != nil {
		log.Fatal(err)
	}
}

func run(cfg config.Config) error {
	p, err := proxy.New(cfg)
	if err != nil {
		return err
	}
	defer p.Close()
	srv := &http.Server{
		Addr: cfg.Server.Listen, Handler: p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second, MaxHeaderBytes: 64 << 10,
	}
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	result := make(chan error, 1)
	go func() { result <- srv.Serve(ln) }()
	log.Printf("LoliaGHProxy listening on %s", ln.Addr())
	select {
	case err := <-result:
		return err
	case <-stop.Done():
	}
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	if err := srv.Shutdown(ctx); err != nil {
		srv.Close()
		return err
	}
	if err := <-result; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
