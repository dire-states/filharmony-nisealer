// Command filharmony-nisealer seals sectors with a non-interactive PoRep on
// its host, driven through control protocol v1. It sends nothing to the
// chain: a sealed sector is committed with filharmony-nicommit.
//
//	filharmony-nisealer [-config nisealer.toml]
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-nisealer/internal/nisealer"
)

func main() {
	configPath := flag.String("config", "", "path to the config file (default nisealer.toml next to the executable, in its parent dir, or in ../run)")
	flag.Parse()
	log.SetOutput(os.Stderr)
	log.SetPrefix("nisealer: ")

	path := *configPath
	if path == "" {
		p, err := config.DefaultPath("nisealer.toml")
		if err != nil {
			log.Fatal(err)
		}
		path = p
	}
	cfg, err := nisealer.LoadConfig(path)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := nisealer.Run(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}
