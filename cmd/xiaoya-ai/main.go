package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"xiaoya-ai/internal/app"
	"xiaoya-ai/internal/config"
	"xiaoya-ai/internal/web"
)

func main() {
	var (
		addr     = flag.String("addr", ":8080", "Web admin HTTP listen address")
		cfgPath  = flag.String("config", config.DefaultConfigPath, "Path to persistent JSON config")
		noHW     = flag.Bool("no-hw", false, "Disable speaker hardware capture/LED/buttons (desktop dev mode)")
	)
	flag.Parse()

	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.Printf("starting xiaoya-ai (addr=%s config=%s hw=%v)", *addr, *cfgPath, !*noHW)

	cfgMgr, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	ctrl := app.NewController(cfgMgr, !*noHW)
	ctrl.Start()
	defer ctrl.Stop()

	srv := web.NewServer(ctrl, cfgMgr)
	httpServer := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("web admin listening on http://0.0.0.0%s", *addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("received signal %s, shutting down...", sig)
	case err := <-errCh:
		log.Printf("http server error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
}
