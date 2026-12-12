// Package nisealer is the non-interactive PoRep sealing daemon: it seals CC
// sectors with the fm-* jobs on its host and writes, next to each sealed
// sector, the bundle a ProveCommitSectorsNI message is made from. It never
// sends a chain message; filharmony-nicommit does that on the miner's host.
package nisealer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"

	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-common/control"
	"github.com/dire-states/filharmony-common/runner"
	"github.com/dire-states/filharmony-common/store"
)

// service is the sealer's state: its sectors and jobs.
type service struct {
	cfg  *Config
	ch   *chain.Chain // nil without [node]; only read
	jobs *runner.Runner
	dir  string // data dir
	lock *os.File

	mu      sync.Mutex
	sectors map[abi.SectorNumber]*sector
	busy    map[abi.SectorNumber]string // sector -> operation in flight
	unsaved map[abi.SectorNumber]string // sector -> why its state isn't on disk
}

// newService opens the data dir (taking its lock) and loads the sectors.
func newService(cfg *Config, ch *chain.Chain) (*service, error) {
	for _, d := range []string{cfg.Storage.DataDir, filepath.Join(cfg.Storage.DataDir, "sectors")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	lock, err := store.Lock(filepath.Join(cfg.Storage.DataDir, "nisealer.lock"))
	if err != nil {
		return nil, err
	}
	s := &service{cfg: cfg, ch: ch, dir: cfg.Storage.DataDir, lock: lock, busy: map[abi.SectorNumber]string{}, unsaved: map[abi.SectorNumber]string{}}
	if err := s.open(); err != nil {
		lock.Close()
		return nil, err
	}
	return s, nil
}

func (s *service) open() error {
	var err error
	if s.jobs, err = runner.New(s.cfg.Storage.BinDir, s.cfg.Storage.ParamsDir, s.cfg.Storage.ParentsDir, s.path("jobs")); err != nil {
		return err
	}
	s.jobs.SetEnv(s.cfg.Tasks.Env)
	if err := s.loadSectors(); err != nil {
		return err
	}
	// Jobs that were running when the daemon last stopped died with it. So
	// did the bookkeeping of one that had just ended: no job runs now, and a
	// sector still naming one would stay locked.
	if _, err := s.jobs.MarkInterrupted(); err != nil {
		return err
	}
	for _, sec := range s.sectors {
		if sec.Job == "" {
			continue
		}
		step, why := "job", "the daemon stopped before the job's outcome was recorded; resume the sector"
		if j, err := s.jobs.Get(sec.Job); err == nil {
			step = strings.TrimPrefix(j.Task, "fm-")
			if j.State == runner.Interrupted {
				why = "interrupted by a daemon restart; resume the sector"
			}
		}
		sec.Job = ""
		sec.fail(step, errors.New(why))
		if err := s.saveSector(sec); err != nil {
			s.unsaved[sec.Number] = err.Error()
		}
	}
	return nil
}

func (s *service) close() { s.lock.Close() }

// shutdownWait is how long a stopping daemon waits for its jobs to end. The
// unit file gives the daemon two minutes in all.
const shutdownWait = 60 * time.Second

// shutdown stops the running jobs and waits for them, so that none outlives
// the daemon: a task process is its own process group and would go on
// sealing with nothing to record its end. The sectors' steps end as
// interrupted, and the sectors are resumed after the restart.
func (s *service) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	s.jobs.Shutdown(ctx)
	if ctx.Err() != nil {
		logf("warning: jobs were still running %s after the stop; the next start ends them", shutdownWait)
	}
}

func (s *service) path(parts ...string) string {
	return filepath.Join(append([]string{s.dir}, parts...)...)
}

func (s *service) sectorDir(n abi.SectorNumber) string { return s.path("sectors", fmt.Sprint(n)) }

// minerID is the numeric actor id of the miner, for prover ids.
func (s *service) minerID() (uint64, error) { return address.IDFromAddress(s.cfg.actor) }

// noMethods is the sealer's allowlist of miner actor methods: it sends
// nothing. (Not nil, which would mean every method the assembly uses.)
var noMethods = []abi.MethodNum{}

// Run starts the sealer from cfg and serves until ctx ends.
func Run(ctx context.Context, cfg *Config) error {
	logf("filharmony-nisealer %s: %s", Version, Experimental)
	var ch *chain.Chain
	if cfg.Node != nil {
		var err error
		if ch, err = chain.New(*cfg.Node, config.Wait{}, cfg.actor); err != nil {
			return err
		}
		ch.Methods = noMethods
	}
	token, err := config.ReadToken(cfg.Control.TokenFile)
	if err != nil {
		return fmt.Errorf("control token: %w", err)
	}
	s, err := newService(cfg, ch)
	if err != nil {
		return err
	}
	defer s.close()
	l, err := control.Listen(cfg.Control.Listen)
	if err != nil {
		return err
	}
	node := "no node: every sector needs a ticket passed in"
	if ch != nil {
		node = "tickets from the node"
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, err = ch.CheckNode(cctx)
		cancel()
		if err != nil {
			logf("warning: %v (no ticket is drawn until this is fixed)", err)
		}
	}
	logf("nisealer %s for miner %s on %s, sectors %d-%d, %d local sectors, %s", cfg.Name, cfg.actor, cfg.Network, cfg.rangeLo, cfg.rangeHi, len(s.sectors), node)
	err = s.server(token).Serve(ctx, l)
	s.shutdown()
	return err
}

func logf(format string, args ...any) { log.Printf(format, args...) }
