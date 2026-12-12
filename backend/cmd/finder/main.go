package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"finder.local/backend/internal/app"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	configPath := flag.String("config", "finder.json", "JSON configuration file")
	webDist := flag.String("web-dist", "", "external Finder Web distribution")
	health := flag.String("healthcheck", "", "check a running instance at this /health URL and exit")
	gray := flag.Bool("gray-read-only", false, "serve a sealed read-only trial snapshot")
	grayScratch := flag.String("gray-scratch", "", "dedicated writable directory for the trial search index")
	flag.Parse()
	if *health != "" {
		client := http.Client{Timeout: 3 * time.Second}
		res, err := client.Get(*health)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("healthcheck: %s", res.Status)
		}
		return nil
	}

	if *gray != (*grayScratch != "") {
		return errors.New("-gray-read-only and -gray-scratch must be used together")
	}
	file, err := os.Open(*configPath)
	if err != nil {
		return err
	}
	defer file.Close()
	var cfg app.Config
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("config must contain a single JSON object")
	}
	if *webDist != "" {
		cfg.WebDist = *webDist
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	deps := app.Dependencies{Now: time.Now, Logger: log.Default(), LookupEnv: os.LookupEnv}
	var finder *app.App
	if *gray {
		finder, err = app.OpenGray(ctx, cfg, deps, *grayScratch)
	} else {
		finder, err = app.Open(ctx, cfg, deps)
	}
	if err != nil {
		return err
	}
	defer finder.Close()
	listen := cfg.Listen
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	srv := &http.Server{
		Addr: listen, Handler: finder, ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout: time.Minute,
	}
	errorsCh := make(chan error, 1)
	go func() { errorsCh <- srv.ListenAndServe() }()
	if *gray {
		log.Printf("Finder gray read-only trial listening on %s", listen)
	} else {
		log.Printf("Finder listening on %s", listen)
	}
	select {
	case err := <-errorsCh:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			_ = srv.Close()
			return err
		}
		if err := <-errorsCh; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
