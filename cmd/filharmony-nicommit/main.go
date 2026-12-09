// Command filharmony-nicommit commits one sector sealed by filharmony-nisealer:
// it sends ProveCommitSectorsNI for the sector of a commit.json, once the
// sealed files are in place on this host and Window PoSt is running.
//
//	filharmony-nicommit [-config nicommit.toml] [-deadline N | -open-at HH:MM] [-yes] commit.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-nisealer/internal/nicommit"
)

func main() {
	configPath := flag.String("config", "", "path to the config file (default nicommit.toml next to the executable, in its parent dir, or in ../run)")
	deadline := flag.Int("deadline", -1, "Window PoSt deadline index to put the sector in")
	openAt := flag.String("open-at", "", "put the sector in the deadline that is open at this local time of day (HH:MM)")
	yes := flag.Bool("yes", false, "send without asking")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "filharmony-nicommit %s\n%s\n", nicommit.Version, nicommit.Experimental)
		fmt.Fprintln(os.Stderr, "usage: filharmony-nicommit [-config nicommit.toml] [-deadline N | -open-at HH:MM] [-yes] commit.json")
		flag.PrintDefaults()
	}
	flag.Parse()
	log.SetOutput(os.Stderr)
	log.SetPrefix("nicommit: ")
	log.SetFlags(0)
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}

	path := *configPath
	if path == "" {
		p, err := config.DefaultPath("nicommit.toml")
		if err != nil {
			log.Fatal(err)
		}
		path = p
	}
	cfg, err := nicommit.LoadConfig(path)
	if err != nil {
		log.Fatal(err)
	}
	o := nicommit.Options{BundlePath: flag.Arg(0), OpenAt: *openAt, Yes: *yes, Out: os.Stderr, In: os.Stdin}
	if *deadline >= 0 {
		d := uint64(*deadline)
		o.Deadline = &d
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out, err := nicommit.Run(ctx, cfg, o)
	// An outcome that comes with an error (a message pushed but not
	// recorded) is printed all the same: it names the message.
	if out != nil {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	}
	if err != nil {
		log.Fatal(err)
	}
	switch out.State {
	case "committed", "already_active":
	default:
		os.Exit(1)
	}
}
