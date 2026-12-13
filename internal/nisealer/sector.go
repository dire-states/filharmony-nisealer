package nisealer

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/crypto"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/runner"
	"github.com/dire-states/filharmony-common/store"
	"github.com/dire-states/filharmony-nisealer/internal/bundle"
)

// Sector states, in order. The sealer runs the steps one after the other by
// itself. A failed step leaves the state unchanged and sets LastError; the
// sector goes on from there when it is resumed.
const (
	stAllocated = "allocated" // number reserved, ticket known, directory created
	stPacked    = "packed"    // fm-ap: CC data and empty replica in place
	stPC1Done   = "pc1_done"  // fm-pc1: SDR layers
	stPC2Done   = "pc2_done"  // fm-pc2: replica and CommR
	stC1Done    = "c1_done"   // fm-c1: vanilla proofs
	stC2Done    = "c2_done"   // fm-c2: the aggregate proof, verified
	stReady     = "ready"     // finalized, commit.json written: ready to hand over
	stRemoved   = "removed"   // files deleted; the number is not used again
)

// stepOf names the step that takes a sector on from each state.
var stepOf = map[string]string{
	stAllocated: "ap", stPacked: "pc1", stPC1Done: "pc2", stPC2Done: "c1", stC1Done: "c2", stC2Done: "finalize",
}

// niSeed is the seed of every non-interactive PoRep, as fm-c2 reports it:
// the value the miner actor verifies with.
var niSeed = strings.Repeat("01", 32)

// sealRandomnessLookback is how far behind the head a seal ticket is drawn
// (policy.SealRandomnessLookback = ChainFinality), so a reorg can't change it.
const sealRandomnessLookback = miner.ChainFinality

// sector is a sector's local record, sectors/<n>/state.json.
type sector struct {
	Number    abi.SectorNumber        `json:"number"`
	State     string                  `json:"state"`
	SealProof abi.RegisteredSealProof `json:"seal_proof"`

	Ticket      string         `json:"ticket"` // hex
	TicketEpoch abi.ChainEpoch `json:"ticket_epoch"`
	// TicketSource is "node" for a ticket this sealer drew, "input" for one
	// it was given.
	TicketSource string `json:"ticket_source"`
	CommD        string `json:"comm_d,omitempty"` // hex
	CommR        string `json:"comm_r,omitempty"` // hex
	Proof        string `json:"proof,omitempty"`  // base64 aggregate

	Job       string        `json:"job,omitempty"` // running job id
	LastError *stepError    `json:"last_error,omitempty"`
	Events    []sectorEvent `json:"events,omitempty"`
	CreatedAt time.Time     `json:"created_at"`
	UpdatedAt time.Time     `json:"updated_at"`
}

type stepError struct {
	Step    string    `json:"step"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

type sectorEvent struct {
	At   time.Time `json:"at"`
	Step string    `json:"step"`
	Note string    `json:"note,omitempty"`
}

const maxEvents = 50

func (sec *sector) event(step, note string) {
	sec.Events = append(sec.Events, sectorEvent{At: time.Now().UTC(), Step: step, Note: note})
	if len(sec.Events) > maxEvents {
		sec.Events = sec.Events[len(sec.Events)-maxEvents:]
	}
}

func (sec *sector) fail(step string, err error) {
	sec.LastError = &stepError{Step: step, Message: err.Error(), At: time.Now().UTC()}
	sec.event(step, "failed: "+err.Error())
}

// retry takes back step's error once that step runs again: the failure
// stays in the events, and a new failure sets it again. Errors of other
// steps stay.
func (sec *sector) retry(step string) {
	if sec.LastError != nil && sec.LastError.Step == step {
		sec.LastError = nil
	}
}

// advance moves the sector to state after step succeeded.
func (sec *sector) advance(step, state, note string) {
	sec.State = state
	sec.LastError = nil
	sec.event(step, note)
}

// sectorPaths are the files of one sector.
type sectorPaths struct {
	Dir, Unsealed, Sealed, Cache, PC1, C1, Bundle string
}

func (s *service) paths(n abi.SectorNumber) sectorPaths {
	d := s.sectorDir(n)
	return sectorPaths{
		Dir:      d,
		Unsealed: filepath.Join(d, "unsealed"),
		Sealed:   filepath.Join(d, "sealed"),
		Cache:    filepath.Join(d, "cache"),
		PC1:      filepath.Join(d, "pc1.json"),
		C1:       filepath.Join(d, "c1.json"),
		Bundle:   filepath.Join(d, bundle.FileName),
	}
}

// saveSector persists sec. Callers hold s.mu.
func (s *service) saveSector(sec *sector) error {
	sec.UpdatedAt = time.Now().UTC()
	return store.WriteJSON(filepath.Join(s.sectorDir(sec.Number), "state.json"), sec)
}

// loadSectors reads every sector record. Called once at startup.
func (s *service) loadSectors() error {
	entries, err := os.ReadDir(s.path("sectors"))
	if err != nil {
		return err
	}
	s.sectors = map[abi.SectorNumber]*sector{}
	for _, e := range entries {
		n, err := strconv.ParseUint(e.Name(), 10, 64)
		if err != nil || !e.IsDir() {
			continue
		}
		var sec sector
		if err := store.ReadJSON(filepath.Join(s.sectorDir(abi.SectorNumber(n)), "state.json"), &sec); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		s.sectors[sec.Number] = &sec
	}
	return nil
}

// lockSector marks sector n busy with op and returns it. The caller must call
// the returned release. Fails if the sector is unknown, removed, or busy.
func (s *service) lockSector(n abi.SectorNumber, op string) (*sector, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sec, ok := s.sectors[n]
	if !ok || sec.State == stRemoved {
		return nil, nil, fmt.Errorf("no sector %d", n)
	}
	if b, ok := s.busy[n]; ok {
		return nil, nil, fmt.Errorf("sector %d is busy (%s)", n, b)
	}
	if sec.Job != "" {
		return nil, nil, fmt.Errorf("sector %d has job %s running; wait for it or cancel it", n, sec.Job)
	}
	s.busy[n] = op
	return sec, func() {
		s.mu.Lock()
		// A job started meanwhile may have ended and marked the sector
		// busy for its next step: that mark is not ours to clear.
		if s.busy[n] == op {
			delete(s.busy, n)
		}
		s.mu.Unlock()
	}, nil
}

// update applies f to sec under s.mu and saves it.
func (s *service) update(sec *sector, f func()) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateLocked(sec, f)
}

// updateLocked is update for callers that hold s.mu. If the save fails the
// change stays in memory, and health reports the sector until a later save
// gets through.
func (s *service) updateLocked(sec *sector, f func()) error {
	f()
	err := s.saveSector(sec)
	if err != nil {
		s.unsaved[sec.Number] = err.Error()
	} else {
		delete(s.unsaved, sec.Number)
	}
	return err
}

// --- ni_sector_create -------------------------------------------------------

type createInput struct {
	SectorNumber *uint64 `json:"sector_number,omitempty" jsonschema:"the sector number to seal, inside this sealer's range; default: the next free one"`
	Ticket       string  `json:"ticket,omitempty" jsonschema:"seal ticket, 32 bytes of hex: the miner's seal randomness at ticket_epoch. Leave out to draw one from the node"`
	TicketEpoch  *int64  `json:"ticket_epoch,omitempty" jsonschema:"the chain epoch the ticket was drawn at; required with ticket"`
}

// sectorCreate reserves a sector number, fixes its seal ticket and starts
// sealing it. The ticket comes from the caller or, with a node, from the
// chain one finality behind the head.
func (s *service) sectorCreate(ctx context.Context, in createInput) (*sectorView, error) {
	if (in.Ticket == "") != (in.TicketEpoch == nil) {
		return nil, errors.New("ticket and ticket_epoch go together: pass both, or neither to draw the ticket from the node")
	}
	ticket, epoch, source := strings.TrimPrefix(strings.ToLower(in.Ticket), "0x"), abi.ChainEpoch(0), "input"
	switch {
	case in.Ticket != "":
		if b, err := hex.DecodeString(ticket); err != nil || len(b) != 32 {
			return nil, errors.New("ticket: want 32 bytes of hex")
		}
		if epoch = abi.ChainEpoch(*in.TicketEpoch); epoch < 0 {
			return nil, errors.New("ticket_epoch: must not be negative")
		}
		// With a node at hand a wrong ticket is caught now, not when the
		// chain refuses the finished sector.
		if s.ch != nil {
			want, err := s.drawTicket(ctx, epoch)
			if err != nil {
				return nil, fmt.Errorf("checking the ticket against the node: %w", err)
			}
			if want != ticket {
				return nil, fmt.Errorf("ticket: the node has a different seal ticket for %s at epoch %d", s.cfg.actor, epoch)
			}
		}
	case s.ch == nil:
		return nil, errors.New("no [node] is configured: pass ticket and ticket_epoch")
	default:
		ts, err := s.ch.CheckNode(ctx)
		if err != nil {
			return nil, err
		}
		epoch, source = max(ts.Height-sealRandomnessLookback, 0), "node"
		if ticket, err = s.drawTicket(ctx, epoch); err != nil {
			return nil, err
		}
	}

	n, err := s.pickNumber(ctx, in.SectorNumber)
	if err != nil {
		return nil, err
	}
	p := s.paths(n)
	if err := os.MkdirAll(p.Dir, 0o755); err != nil {
		return nil, err
	}
	sec := &sector{Number: n, State: stAllocated, SealProof: s.cfg.Miner.SealProof,
		Ticket: ticket, TicketEpoch: epoch, TicketSource: source, CreatedAt: time.Now().UTC()}
	sec.event("create", fmt.Sprintf("ticket of epoch %d from the %s", epoch, source))
	s.mu.Lock()
	if _, ok := s.sectors[n]; ok {
		s.mu.Unlock()
		return nil, fmt.Errorf("sector %d was created concurrently; try again", n)
	}
	if err := s.saveSector(sec); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	// Busy from the moment the sector can be found until its first job is
	// on it, so that no resume or remove gets in between (as between two
	// steps, in jobDone).
	s.busy[n] = "create"
	s.sectors[n] = sec
	s.mu.Unlock()

	err = s.startNext(sec)
	_ = s.update(sec, func() {
		// The job may have ended already and marked the sector busy for
		// its next step: that mark is not ours to clear.
		if s.busy[n] == "create" {
			delete(s.busy, n)
		}
		if err != nil {
			sec.fail(stepOf[sec.State], err)
		}
	})
	return s.view(sec), nil
}

// drawTicket reads the miner's seal randomness at epoch from the node.
func (s *service) drawTicket(ctx context.Context, epoch abi.ChainEpoch) (string, error) {
	ts, err := s.ch.CheckNode(ctx)
	if err != nil {
		return "", err
	}
	if epoch >= ts.Height {
		return "", fmt.Errorf("ticket epoch %d is not behind the head (%d)", epoch, ts.Height)
	}
	ent, err := actors.AddrEntropy(s.cfg.actor)
	if err != nil {
		return "", err
	}
	rand, err := s.ch.Node.StateGetRandomnessFromTickets(ctx, crypto.DomainSeparationTag_SealRandomness, epoch, ent, ts.Cids)
	if err != nil {
		return "", fmt.Errorf("drawing seal ticket: %w", err)
	}
	return hex.EncodeToString(rand), nil
}

// pickNumber returns the sector number to seal: want, or the next free one
// in the range. Numbers of removed sectors are not used again, and with a
// node neither are numbers the chain has allocated.
func (s *service) pickNumber(ctx context.Context, want *uint64) (abi.SectorNumber, error) {
	s.mu.Lock()
	live := 0
	next := s.cfg.rangeLo
	for n, sec := range s.sectors {
		if sec.State != stRemoved {
			live++
		}
		if n >= next {
			next = n + 1
		}
	}
	taken := false
	if want != nil {
		_, taken = s.sectors[abi.SectorNumber(*want)]
	}
	s.mu.Unlock()
	if live >= s.cfg.Limits.MaxSectors {
		return 0, fmt.Errorf("already %d sectors, the configured limit (limits.max_sectors); remove handed-over ones with ni_sector_remove", live)
	}
	allocated := func(n abi.SectorNumber) (bool, error) {
		if s.ch == nil {
			return false, nil
		}
		used, err := s.ch.Node.StateMinerSectorAllocated(ctx, s.cfg.actor, n)
		if err != nil {
			return false, fmt.Errorf("checking sector number %d: %w", n, err)
		}
		return used, nil
	}
	if want != nil {
		n := abi.SectorNumber(*want)
		if n < s.cfg.rangeLo || n > s.cfg.rangeHi {
			return 0, fmt.Errorf("sector number %d is outside this sealer's range %d-%d (sector_numbers)", n, s.cfg.rangeLo, s.cfg.rangeHi)
		}
		if taken {
			return 0, fmt.Errorf("sector number %d was already used here", n)
		}
		if used, err := allocated(n); err != nil {
			return 0, err
		} else if used {
			return 0, fmt.Errorf("sector number %d is already allocated on chain", n)
		}
		return n, nil
	}
	// However many allocated numbers come in a row: the range and the
	// caller's patience bound the search.
	for {
		if next > s.cfg.rangeHi {
			return 0, fmt.Errorf("sector number range %d-%d is used up (sector_numbers)", s.cfg.rangeLo, s.cfg.rangeHi)
		}
		used, err := allocated(next)
		if err != nil {
			return 0, err
		}
		if !used {
			return next, nil
		}
		next++
	}
}

// --- the sealing pipeline (async jobs) --------------------------------------

// startNext starts the step that takes sec on from its state, as a
// background job. When the job succeeds the next step starts by itself.
// Callers don't hold s.mu, and no job of the sector runs.
func (s *service) startNext(sec *sector) error {
	s.mu.Lock()
	cur := *sec
	s.mu.Unlock()
	step, ok := stepOf[cur.State]
	if !ok {
		return fmt.Errorf("sector %d is %s; nothing to run", cur.Number, cur.State)
	}
	mid, err := s.minerID()
	if err != nil {
		return err
	}
	p := s.paths(cur.Number)
	sn := uint64(cur.Number)

	var (
		task string
		req  any
		then func(sec *sector, res json.RawMessage) error
	)
	switch step {
	case "ap":
		task = "fm-ap"
		req = map[string]any{"seal_proof": cur.SealProof, "cache_dir": p.Cache, "unsealed_path": p.Unsealed, "sealed_path": p.Sealed}
		then = func(sec *sector, res json.RawMessage) error {
			var r struct {
				CommD string `json:"comm_d"`
			}
			if err := json.Unmarshal(res, &r); err != nil {
				return err
			}
			sec.CommD = r.CommD
			sec.advance(step, stPacked, "CommD "+r.CommD)
			return nil
		}
	case "pc1":
		task = "fm-pc1"
		req = map[string]any{"seal_proof": cur.SealProof, "miner_id": mid, "sector_number": sn, "ticket": cur.Ticket,
			"cache_dir": p.Cache, "unsealed_path": p.Unsealed, "sealed_path": p.Sealed, "out_file": p.PC1}
		then = func(sec *sector, _ json.RawMessage) error {
			sec.advance(step, stPC1Done, "")
			return nil
		}
	case "pc2":
		task = "fm-pc2"
		req = map[string]any{"pc1_file": p.PC1, "cache_dir": p.Cache, "sealed_path": p.Sealed}
		then = func(sec *sector, res json.RawMessage) error {
			var r struct {
				CommR string `json:"comm_r"`
				CommD string `json:"comm_d"`
			}
			if err := json.Unmarshal(res, &r); err != nil {
				return err
			}
			if r.CommD != sec.CommD {
				return fmt.Errorf("pc2 CommD %s differs from the packed CommD %s", r.CommD, sec.CommD)
			}
			sec.CommR = r.CommR
			sec.advance(step, stPC2Done, "CommR "+r.CommR)
			return nil
		}
	case "c1":
		// No seed: a non-interactive PoRep draws its challenges from the
		// replica itself.
		task = "fm-c1"
		req = map[string]any{"seal_proof": cur.SealProof, "miner_id": mid, "sector_number": sn, "ticket": cur.Ticket,
			"comm_r": cur.CommR, "comm_d": cur.CommD, "cache_dir": p.Cache, "sealed_path": p.Sealed, "out_file": p.C1}
		then = func(sec *sector, _ json.RawMessage) error {
			sec.advance(step, stC1Done, "")
			return nil
		}
	case "c2":
		task = "fm-c2"
		req = map[string]any{"c1_file": p.C1, "miner_id": mid, "sector_number": sn}
		then = func(sec *sector, res json.RawMessage) error {
			var r struct {
				Proof    string `json:"proof"`
				Verified bool   `json:"verified"`
				CommR    string `json:"comm_r"`
				Seed     string `json:"seed"`
				Ticket   string `json:"ticket"`
			}
			if err := json.Unmarshal(res, &r); err != nil {
				return err
			}
			if !r.Verified {
				return errors.New("c2 returned an unverified proof")
			}
			if r.CommR != sec.CommR || r.Ticket != sec.Ticket || r.Seed != niSeed {
				return errors.New("c2 proof was made for a different CommR or ticket, or with a seed the chain doesn't verify with")
			}
			sec.Proof = r.Proof
			sec.advance(step, stC2Done, "aggregate proof verified")
			return nil
		}
	case "finalize":
		// Nothing later needs the layers: the proof depends on no seed
		// that could still change.
		task = "fm-finalize"
		req = map[string]any{"cache_dir": p.Cache, "delete_files": []string{p.Unsealed, p.PC1, p.C1}}
		then = func(sec *sector, _ json.RawMessage) error {
			if err := s.writeBundle(sec); err != nil {
				return fmt.Errorf("writing %s: %w", bundle.FileName, err)
			}
			sec.advance(step, stReady, "finalized, "+bundle.FileName+" written")
			return nil
		}
	}

	// The job's end (jobDone) needs s.mu, so holding it here means the job
	// id is on the sector before a job that fails at once can clear it.
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.jobs.Start(task, &sn, req, runner.PrioSealing, func(j *runner.Job) { s.jobDone(sec, step, j, then) })
	if err != nil {
		return err
	}
	_ = s.updateLocked(sec, func() { sec.Job = j.ID; sec.event(step, "job "+j.ID+" started"); sec.retry(step) })
	return nil
}

func (s *service) jobDone(sec *sector, step string, j *runner.Job, then func(*sector, json.RawMessage) error) {
	goOn, mark := false, "next step after "+step
	_ = s.update(sec, func() {
		sec.Job = ""
		if j.State != runner.Done {
			msg := j.State
			if j.Error != nil {
				msg = j.Error.Error()
			}
			sec.fail(step, errors.New(msg))
			return
		}
		if err := then(sec, j.Result); err != nil {
			sec.fail(step, err)
			return
		}
		// Busy until the next step's job is on the sector, so nothing
		// removes or resumes it in between.
		if goOn = sec.State != stReady; goOn {
			s.busy[sec.Number] = mark
		}
	})
	if !goOn {
		return
	}
	err := s.startNext(sec)
	_ = s.update(sec, func() {
		// Only our own mark: the job just started may have ended and set
		// the one for the step after it.
		if s.busy[sec.Number] == mark {
			delete(s.busy, sec.Number)
		}
		if err != nil {
			sec.fail(stepOf[sec.State], err)
		}
	})
}

// writeBundle writes the sector's commit.json. Callers hold s.mu.
func (s *service) writeBundle(sec *sector) error {
	sealed, err := bundle.SealedCID(sec.CommR)
	if err != nil {
		return err
	}
	return bundle.Write(s.paths(sec.Number).Bundle, &bundle.Bundle{
		V: bundle.Version, Network: s.cfg.Network, Miner: s.cfg.actor.String(),
		SectorNumber: sec.Number, SealProof: sec.SealProof,
		CommR: sec.CommR, SealedCID: sealed.String(),
		Ticket: sec.Ticket, SealRandEpoch: sec.TicketEpoch, CommitBefore: bundle.CommitBefore(sec.TicketEpoch),
		Proof: sec.Proof, CreatedAt: time.Now().UTC(),
	})
}

// sectorResume takes a sector on from where a step failed or a restart
// interrupted it.
func (s *service) sectorResume(n abi.SectorNumber) (*sectorView, error) {
	sec, release, err := s.lockSector(n, "resume")
	if err != nil {
		return nil, err
	}
	defer release()
	if sec.State == stReady {
		return nil, fmt.Errorf("sector %d is ready; there is nothing to resume", n)
	}
	if err := s.startNext(sec); err != nil {
		return nil, err
	}
	return s.view(sec), nil
}

// sectorRemove deletes a sector's files, in any state, once no job runs for
// it. Its record stays, so that its number is not sealed a second time.
func (s *service) sectorRemove(n abi.SectorNumber) (*sectorView, error) {
	sec, release, err := s.lockSector(n, "remove")
	if err != nil {
		return nil, err
	}
	defer release()
	p := s.paths(n)
	for _, f := range []string{p.Unsealed, p.Sealed, p.PC1, p.C1, p.Bundle} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if err := os.RemoveAll(p.Cache); err != nil {
		return nil, err
	}
	if err := s.update(sec, func() { sec.Proof = ""; sec.advance("remove", stRemoved, "") }); err != nil {
		return nil, err
	}
	return s.view(sec), nil
}

// --- views -------------------------------------------------------------------

// sectorView is a sector as the tools show it.
type sectorView struct {
	*sector
	Next    string     `json:"next"`
	OnChain *chainView `json:"on_chain,omitempty"`
	// The files to hand over, once the sector is ready.
	Dir          string         `json:"dir"`
	Bundle       string         `json:"bundle,omitempty"`
	CommitBefore abi.ChainEpoch `json:"commit_before_epoch,omitempty"`
}

// chainView is what the chain holds under a ready sector's number. The
// sealer never commits, so this is the only way it learns that a sector was
// handed over.
type chainView struct {
	// Committed: the miner has the sector with this replica.
	Committed  bool           `json:"committed"`
	Activation abi.ChainEpoch `json:"activation,omitempty"`
	// OtherReplica: the number holds a different replica; this one can't be
	// committed any more.
	OtherReplica bool `json:"other_replica,omitempty"`
}

// chainLookupTimeout bounds the chain lookups of one list or status call.
const chainLookupTimeout = 5 * time.Second

// onChain asks the node about the ready sectors among secs. Without a node,
// or for a sector the node can't tell about, there is no entry.
func (s *service) onChain(ctx context.Context, secs []*sector) map[abi.SectorNumber]*chainView {
	out := map[abi.SectorNumber]*chainView{}
	if s.ch == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, chainLookupTimeout)
	defer cancel()
	for _, sec := range secs {
		// A removed sector keeps its CommR: it was most likely handed over.
		if (sec.State != stReady && sec.State != stRemoved) || sec.CommR == "" || ctx.Err() != nil {
			continue
		}
		si, err := s.ch.Node.StateSectorGetInfo(ctx, s.cfg.actor, sec.Number)
		if err != nil || si == nil {
			continue
		}
		mine, err := bundle.SealedCID(sec.CommR)
		if err != nil {
			continue
		}
		if si.SealedCID.Equals(mine) {
			out[sec.Number] = &chainView{Committed: true, Activation: si.Activation}
		} else {
			out[sec.Number] = &chainView{OtherReplica: true}
		}
	}
	return out
}

// next names what happens with the sector now; cv is the chain's view of a
// ready or removed sector, if known.
func (sec *sector) next(p sectorPaths, cv *chainView) string {
	switch {
	case sec.Job != "":
		return "wait for job " + sec.Job + " (the steps follow each other by themselves)"
	case sec.State == stRemoved && cv != nil && cv.Committed:
		return fmt.Sprintf("handed over: on chain since epoch %d, proven by wdpost from the miner's sectors dir; this copy is freed", cv.Activation)
	case sec.State == stRemoved:
		return "nothing: removed"
	case sec.State == stReady && cv != nil && cv.Committed:
		return fmt.Sprintf("committed: on chain since epoch %d, proven by wdpost from the miner's sectors dir; once its first Window PoSt went through, ni_sector_remove frees this copy", cv.Activation)
	case sec.State == stReady && cv != nil && cv.OtherReplica:
		return fmt.Sprintf("sector %d holds another replica on chain: this one can't be committed; ni_sector_remove frees it", sec.Number)
	case sec.State == stReady:
		return fmt.Sprintf("copy %s and %s into <sectors dir>/%d/ on the miner's host, then run filharmony-nicommit on %s", p.Sealed, p.Cache, sec.Number, p.Bundle)
	case sec.LastError != nil:
		return "ni_sector_resume (" + sec.LastError.Step + " failed: see last_error)"
	}
	return "ni_sector_resume"
}

// view copies sec for a reply. Callers don't hold s.mu.
func (s *service) view(sec *sector) *sectorView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked(sec, nil)
}

func (s *service) viewLocked(sec *sector, cv *chainView) *sectorView {
	cp := *sec
	cp.Events = slices.Clone(sec.Events)
	// The proof is in commit.json; it only clutters a status.
	cp.Proof = ""
	p := s.paths(sec.Number)
	v := &sectorView{sector: &cp, Next: sec.next(p, cv), Dir: p.Dir, OnChain: cv}
	if sec.State != stRemoved {
		v.CommitBefore = bundle.CommitBefore(sec.TicketEpoch)
	}
	if sec.State == stReady {
		v.Bundle = p.Bundle
	}
	return v
}

func (s *service) sectorStatus(ctx context.Context, n abi.SectorNumber) (*sectorView, error) {
	s.mu.Lock()
	sec, ok := s.sectors[n]
	var cp sector
	if ok {
		cp = *sec
	}
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no sector %d", n)
	}
	// The node is asked without s.mu held: it may be slow.
	cv := s.onChain(ctx, []*sector{&cp})[n]
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked(s.sectors[n], cv), nil
}

type sectorSummary struct {
	Number       abi.SectorNumber `json:"number"`
	State        string           `json:"state"`
	Job          string           `json:"job,omitempty"`
	LastError    string           `json:"last_error,omitempty"`
	Next         string           `json:"next"`
	CommitBefore abi.ChainEpoch   `json:"commit_before_epoch,omitempty"`
	OnChain      *chainView       `json:"on_chain,omitempty"`
	UpdatedAt    time.Time        `json:"updated_at"`
}

func (s *service) sectorList(ctx context.Context) []sectorSummary {
	s.mu.Lock()
	var look []*sector
	for _, sec := range s.sectors {
		if sec.State == stReady || sec.State == stRemoved {
			cp := *sec
			look = append(look, &cp)
		}
	}
	s.mu.Unlock()
	// The node is asked without s.mu held: it may be slow.
	cvs := s.onChain(ctx, look)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []sectorSummary{}
	for _, sec := range s.sectors {
		cv := cvs[sec.Number]
		if sec.State != stReady && sec.State != stRemoved {
			cv = nil // it changed meanwhile
		}
		row := sectorSummary{Number: sec.Number, State: sec.State, Job: sec.Job, Next: sec.next(s.paths(sec.Number), cv), OnChain: cv, UpdatedAt: sec.UpdatedAt}
		if sec.State != stRemoved {
			row.CommitBefore = bundle.CommitBefore(sec.TicketEpoch)
		}
		if sec.LastError != nil {
			row.LastError = sec.LastError.Step + ": " + sec.LastError.Message
		}
		out = append(out, row)
	}
	slices.SortFunc(out, func(a, b sectorSummary) int { return int(a.Number) - int(b.Number) })
	return out
}
