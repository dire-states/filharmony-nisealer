package nisealer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/filecoin-project/go-state-types/abi"

	"github.com/dire-states/filharmony-common/control"
	"github.com/dire-states/filharmony-common/runner"
)

// Version is reported in /v1/status.
const Version = "0.1.0-experimental"

// Experimental is logged when the daemon starts.
const Experimental = "experimental software: built for a private test network, not audited; do not use on mainnet"

// srsFile is the SnarkPack SRS the aggregate proof is made with.
const srsFile = "v28-fil-inner-product-v1.srs"

type sectorInput struct {
	Sector uint64 `json:"sector" jsonschema:"sector number"`
}

type jobInput struct {
	ID string `json:"id" jsonschema:"job id"`
}

type jobWaitInput struct {
	ID             string `json:"id" jsonschema:"job id"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"how long to wait before returning with the job still running (default 50, max 86400)"`
}

type jobWaitResult struct {
	Job      *runner.Job `json:"job"`
	Finished bool        `json:"finished"`
	Note     string      `json:"note,omitempty"`
}

type jobListInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"how many recent jobs (default 20)"`
}

// Bounds for ni_job_wait. The default stays under the 60s tool timeout many
// MCP clients enforce.
const (
	jobWaitDefault = 50 * time.Second
	jobWaitMax     = 24 * time.Hour
)

func (s *service) jobWait(ctx context.Context, in jobWaitInput) (*jobWaitResult, error) {
	d := jobWaitDefault
	if in.TimeoutSeconds > 0 {
		d = min(time.Duration(in.TimeoutSeconds)*time.Second, jobWaitMax)
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	j, err := s.jobs.Wait(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	out := &jobWaitResult{Job: j, Finished: j.State != runner.Running}
	if out.Finished {
		if j.Sector != nil {
			out.Note = fmt.Sprintf("finished; ni_sector_status %d shows where the sector is now", *j.Sector)
		}
	} else {
		out.Note = fmt.Sprintf("still running after %s; call ni_job_wait again to keep waiting", time.Since(j.StartedAt).Round(time.Second))
	}
	return out, nil
}

// server returns the control server with the sealer's tools. Their names
// carry a prefix so they never collide with the interactive sealer's in a
// front end that lists both.
func (s *service) server(token string) *control.Server {
	srv := control.NewServer("nisealer", s.cfg.Name, Version, token)
	srv.Health = s.health
	add := func(name, title, desc string, kind control.Kind, f func(abi.SectorNumber) (any, error)) {
		control.Add(srv, name, title, desc, kind, func(_ context.Context, in sectorInput) (any, error) { return f(abi.SectorNumber(in.Sector)) })
	}

	control.Add(srv, "ni_sector_create", "Seal a sector (NI-PoRep)",
		"Reserve a sector number and seal it as an empty (CC) sector with a non-interactive PoRep, as a chain of background jobs: ap, pc1, pc2, c1, c2 (the aggregate proof, verified), finalize. "+
			"Nothing is sent to the chain. The seal ticket is drawn from the node, or passed in (ticket and ticket_epoch) when this sealer has none. "+
			"Returns at once; poll ni_sector_status. A ready sector has its sealed file, cache and commit.json in its directory, to be copied to the miner's host and committed there with filharmony-nicommit.",
		control.Local, func(ctx context.Context, in createInput) (any, error) { return s.sectorCreate(ctx, in) })
	add("ni_sector_resume", "Resume sealing",
		"Take a sector on from the step that failed or that a restart interrupted. The steps after it follow by themselves.",
		control.Local, func(n abi.SectorNumber) (any, error) { return s.sectorResume(n) })
	control.Add(srv, "ni_sector_status", "Sector status",
		"One sector in detail: its state, ticket, commitments, running job, last error, event history, where its files are, the epoch by which it must be committed, whether the chain has it (on_chain, for a ready sector when the node is configured), and what to do next.",
		control.Read, func(ctx context.Context, in sectorInput) (any, error) {
			return s.sectorStatus(ctx, abi.SectorNumber(in.Sector))
		})
	control.Add(srv, "ni_sector_list", "List sectors",
		"All of this sealer's sectors with their state, running job, last error, next step and, for a ready sector when the node is configured, whether the chain has it (on_chain).",
		control.Read, func(ctx context.Context, _ control.NoInput) (any, error) { return s.sectorList(ctx), nil })
	add("ni_sector_remove", "Remove sector",
		"Delete a sector's files here (sealed file, cache, commit.json), in any state: after it was copied to the miner's host, or to give it up. The chain is not touched, and the number is not sealed again by this sealer.",
		control.Local, func(n abi.SectorNumber) (any, error) { return s.sectorRemove(n) })

	control.Add(srv, "ni_job_list", "List jobs", "Recent sealing jobs of this sealer, newest first.",
		control.Read, func(_ context.Context, in jobListInput) (any, error) {
			if in.Limit <= 0 {
				in.Limit = 20
			}
			return s.jobs.List(in.Limit)
		})
	control.Add(srv, "ni_job_status", "Job status", "One job: its state, duration, result or error, and the end of its log on failure.",
		control.Read, func(_ context.Context, in jobInput) (any, error) { return s.jobs.Get(in.ID) })
	control.Add(srv, "ni_job_wait", "Wait for job",
		"Wait until a job finishes, then return it as ni_job_status does. Returns early with finished=false when timeout_seconds runs out; calling again just keeps waiting. "+
			"A sector is sealed by several jobs in a row: its state, not one job, tells when it is ready.",
		control.Read, func(ctx context.Context, in jobWaitInput) (any, error) { return s.jobWait(ctx, in) })
	control.Add(srv, "ni_job_cancel", "Cancel job",
		"Stop a running sealing job. The sector stays in its previous state and can be resumed.",
		control.Local, func(_ context.Context, in jobInput) (any, error) {
			if !s.jobs.Cancel(in.ID) {
				return nil, fmt.Errorf("job %q is not running", in.ID)
			}
			return map[string]any{"id": in.ID, "canceled": true}, nil
		})
	srv.MarkDestructive("ni_sector_remove", "ni_job_cancel")
	return srv
}

// statusDetail is the sealer's /v1/status detail.
type statusDetail struct {
	Actor         string         `json:"actor"`
	Network       string         `json:"network"`
	SectorNumbers string         `json:"sector_numbers"`
	SealProof     int64          `json:"seal_proof"`
	SectorsDir    string         `json:"sectors_dir"`
	Sectors       int            `json:"sectors"`
	Busy          int            `json:"busy"`
	Running       int            `json:"jobs_running"`
	Node          bool           `json:"node_configured"`
	Binaries      bool           `json:"task_binaries_present"`
	Params        bool           `json:"proof_params_present"`
	TaskEnv       []string       `json:"task_env,omitempty"` // names of the [tasks] env variables, not their values
	States        map[string]int `json:"states"`
}

// health checks the binaries, the params and, if there is one, the node:
// everything a front end on another host can't see.
func (s *service) health(ctx context.Context) ([]string, any) {
	d := &statusDetail{Actor: s.cfg.actor.String(), Network: s.cfg.Network, SectorNumbers: s.cfg.SectorNumbers, SealProof: int64(s.cfg.Miner.SealProof),
		SectorsDir: s.path("sectors"), States: map[string]int{}, TaskEnv: s.cfg.Tasks.EnvKeys(), Node: s.ch != nil, Binaries: true}
	var problems []string
	s.mu.Lock()
	for _, sec := range s.sectors {
		if sec.State != stRemoved {
			d.Sectors++
			d.States[sec.State]++
		}
		if sec.Job != "" {
			d.Running++
		}
	}
	d.Busy = len(s.busy)
	for n, why := range s.unsaved {
		problems = append(problems, fmt.Sprintf("sector %d: its state could not be saved (%s); what the daemon knows about it is lost if it stops now", n, why))
	}
	s.mu.Unlock()
	if s.ch != nil {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, err := s.ch.CheckNode(cctx); err != nil {
			problems = append(problems, "node: "+err.Error())
		}
	}
	for _, b := range []string{"fm-ap", "fm-pc1", "fm-pc2", "fm-c1", "fm-c2", "fm-finalize"} {
		if _, err := os.Stat(filepath.Join(s.cfg.Storage.BinDir, b)); err != nil {
			d.Binaries = false
			problems = append(problems, "missing task binary "+b+" in "+s.cfg.Storage.BinDir+"; run make in the filosophy repo")
		}
	}
	if m, _ := filepath.Glob(filepath.Join(s.cfg.Storage.ParamsDir, "*.params")); len(m) == 0 {
		problems = append(problems, "no proof params in "+s.cfg.Storage.ParamsDir)
	} else if _, err := os.Stat(filepath.Join(s.cfg.Storage.ParamsDir, srsFile)); err != nil {
		problems = append(problems, "missing "+srsFile+" in "+s.cfg.Storage.ParamsDir+": the aggregate proof can't be made without it")
	} else {
		d.Params = true
	}
	return problems, d
}
