package nicommit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/dline"
	"github.com/ipfs/go-cid"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/config"
	"github.com/dire-states/filharmony-common/control"
	"github.com/dire-states/filharmony-common/fil"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/post"
	"github.com/dire-states/filharmony-common/runner"
	"github.com/dire-states/filharmony-common/store"
	"github.com/dire-states/filharmony-nisealer/internal/bundle"
)

// Version is printed with the usage.
const Version = "0.1.0-experimental"

// Experimental is printed with the usage and before the question.
const Experimental = "experimental software: built for a private test network, not audited; do not use on mainnet"

// inclusionMargin is how many epochs a commit is given to land before its
// deadline stops taking new sectors.
const inclusionMargin = 10

// Options are one run's arguments.
type Options struct {
	BundlePath string
	// Deadline is the Window PoSt deadline to put the sector in; OpenAt
	// picks the one open at that local time of day ("15:04") instead. With
	// neither, the config's proving_deadline is used.
	Deadline *uint64
	OpenAt   string
	// Yes skips the question before the message is sent.
	Yes bool
	Out io.Writer
	In  io.Reader
}

// Outcome is what a run did.
type Outcome struct {
	Sector abi.SectorNumber `json:"sector"`
	// State: committed, already_active, pending, dropped, failed or declined.
	State     string        `json:"state"`
	Deadline  *uint64       `json:"deadline,omitempty"`
	Partition *uint64       `json:"partition,omitempty"`
	NextOpen  time.Time     `json:"next_open,omitzero"`
	Message   *chain.Result `json:"message,omitempty"`
	Note      string        `json:"note,omitempty"`
	// Warnings are checks that could not be made as they should.
	Warnings []string `json:"warnings,omitempty"`
}

// record is state_dir/<miner>-<n>.json: the commit message of one sector. It
// is written before the message is waited for, so a second run never sends a
// second one.
type record struct {
	Miner        string           `json:"miner"`
	SectorNumber abi.SectorNumber `json:"sector_number"`
	SealedCID    string           `json:"sealed_cid"`
	Deadline     uint64           `json:"deadline"`
	Expiration   abi.ChainEpoch   `json:"expiration"`
	PledgeFIL    string           `json:"pledge_fil"`
	// CID is the message pushed and not yet known to have failed or got
	// lost; nil once it did, and the next run sends a new one.
	CID      *cid.Cid      `json:"cid,omitempty"`
	Message  *chain.Result `json:"message,omitempty"`
	PushedAt time.Time     `json:"pushed_at,omitzero"`
	Done     bool          `json:"done,omitempty"`
}

// Committer commits sectors of one miner.
type Committer struct {
	cfg    *Config
	ch     *chain.Chain
	wdpost *control.Client
	jobs   *runner.Runner
	lock   *os.File
	now    func() time.Time
}

// New opens the state dir (taking its lock) for cfg's miner.
func New(cfg *Config, ch *chain.Chain, wdpost *control.Client) (*Committer, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		return nil, err
	}
	lock, err := store.Lock(filepath.Join(cfg.StateDir, "nicommit.lock"))
	if err != nil {
		return nil, err
	}
	jobs, err := runner.New(cfg.Storage.BinDir, cfg.Storage.ParamsDir, cfg.Storage.ParentsDir, filepath.Join(cfg.StateDir, "jobs"))
	if err != nil {
		lock.Close()
		return nil, err
	}
	jobs.SetEnv(cfg.Tasks.Env)
	return &Committer{cfg: cfg, ch: ch, wdpost: wdpost, jobs: jobs, lock: lock, now: time.Now}, nil
}

func (c *Committer) Close() { c.lock.Close() }

// Run commits the sector of o.BundlePath with cfg.
func Run(ctx context.Context, cfg *Config, o Options) (*Outcome, error) {
	ch, err := chain.New(cfg.Node, cfg.Wait, cfg.actor)
	if err != nil {
		return nil, err
	}
	ch.Methods = commitMethods
	wdToken, err := config.ReadToken(cfg.WdPoSt.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("wdpost token: %w", err)
	}
	c, err := New(cfg, ch, control.NewClient("wdpost", cfg.WdPoSt.URL, wdToken))
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.Commit(ctx, o)
}

// commitMethods is all the tool ever sends to the miner actor.
var commitMethods = []abi.MethodNum{actors.MethodProveCommitSectorsNI}

func (c *Committer) recordPath(n abi.SectorNumber) string {
	return filepath.Join(c.cfg.StateDir, fmt.Sprintf("%s-%d.json", c.cfg.actor, n))
}

func (c *Committer) say(o Options, format string, args ...any) {
	if o.Out != nil {
		fmt.Fprintf(o.Out, format+"\n", args...)
	}
}

// Commit sends ProveCommitSectorsNI for the bundle's sector, unless anything
// speaks against it: every check comes before the message, because a sector
// on chain whose files aren't where Window PoSt looks faults at its first
// deadline.
func (c *Committer) Commit(ctx context.Context, o Options) (*Outcome, error) {
	maddr := c.cfg.actor
	b, err := bundle.Read(o.BundlePath)
	if err != nil {
		return nil, err
	}
	n := b.SectorNumber
	if b.MinerAddr != maddr {
		return nil, fmt.Errorf("the sector was sealed for miner %s, not %s: its replica can't be committed by another miner", b.MinerAddr, maddr)
	}
	if b.Network != c.ch.Network {
		return nil, fmt.Errorf("the sector was sealed for network %q, not %q", b.Network, c.ch.Network)
	}

	// A message from an earlier run may still be on its way: wait for it
	// instead of sending another. Only one the node has lost is sent again.
	var rec record
	switch err := store.ReadJSON(c.recordPath(n), &rec); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case rec.SealedCID != b.SealedCID:
		return nil, fmt.Errorf("%s records a commit of sector %d with another replica (%s); this bundle has %s", c.recordPath(n), n, rec.SealedCID, b.SealedCID)
	case rec.CID != nil && !rec.Done:
		c.say(o, "sector %d: waiting for the commit message %s sent earlier", n, rec.CID)
		res, l := c.ch.Resume(ctx, *rec.CID)
		if res.Status != chain.StatusDropped {
			return c.after(ctx, o, b, &rec, res, l)
		}
		c.say(o, "sector %d: the node lost that message before it landed; checking again and sending a new one", n)
	}

	ts, err := c.ch.CheckNode(ctx)
	if err != nil {
		return nil, err
	}
	if out, err := c.checkChain(ctx, o, b, ts); out != nil || err != nil {
		return out, err
	}
	mi, err := c.ch.Node.StateMinerInfo(ctx, maddr)
	if err != nil {
		return nil, fmt.Errorf("getting miner info: %w", err)
	}
	ssize, err := b.SealProof.SectorSize()
	if err != nil {
		return nil, err
	}
	if mi.SectorSize != ssize {
		return nil, fmt.Errorf("the sector is %d bytes, miner %s takes sectors of %d", ssize, maddr, mi.SectorSize)
	}

	sched, err := c.schedule(ctx, ts)
	if err != nil {
		return nil, err
	}
	dl, err := c.pickDeadline(o, sched)
	if err != nil {
		return nil, err
	}
	open, err := sched.takes(dl)
	if err != nil {
		return nil, err
	}

	// A new sector must be proven in its first Window PoSt deadline or it
	// faults; never activate one unless wdpost is proving, and has the
	// sector's files where it looks for them.
	wdDirs, err := c.checkWdPoSt(ctx)
	if err != nil {
		return nil, err
	}
	dirs, warnings := c.sectorsDirs(o, wdDirs)
	dir, err := c.checkFiles(ctx, o, b, ssize, dirs)
	if err != nil {
		return nil, err
	}

	exp := ts.Height + abi.ChainEpoch(c.cfg.Limits.SectorLifetimeDays)*builtin.EpochsInDay
	if max := ts.Height + miner.MaxSectorExpirationExtension - builtin.EpochsInDay; exp > max {
		exp = max
	}
	// FIP-0118 (nv29): every sector counts as fully verified for pledge.
	p, err := c.ch.Node.StateMinerInitialPledgeForSector(ctx, exp-ts.Height, ssize, uint64(ssize))
	if err != nil {
		return nil, fmt.Errorf("getting initial pledge: %w", err)
	}
	pledge := chain.ToGo(p)
	if err := chain.CapFIL("the initial pledge", pledge, c.cfg.maxPledge); err != nil {
		return nil, err
	}
	mid, err := address.IDFromAddress(maddr)
	if err != nil {
		return nil, err
	}
	params, err := actors.ProveCommitNIParams(b.SealProof, abi.ActorID(mid),
		[]actors.NISector{{Number: n, SealedCID: b.Sealed, TicketEpoch: b.SealRandEpoch, Expiration: exp}}, b.ProofRaw, dl)
	if err != nil {
		return nil, err
	}
	worker, err := c.ch.Worker(ctx)
	if err != nil {
		return nil, err
	}

	c.say(o, "sector %d of %s (%s, seal proof %d)", n, maddr, sizeString(ssize), b.SealProof)
	c.say(o, "  replica      %s", b.SealedCID)
	c.say(o, "  files        %s", dir)
	c.say(o, "  deadline     %d, next open at epoch %d, about %s", dl, open, sched.at(open).Local().Format("Mon 15:04"))
	c.say(o, "  expiration   epoch %d (%d days)", exp, (exp-ts.Height)/builtin.EpochsInDay)
	c.say(o, "  pledge       %s FIL sent with the message, fee at most %s FIL, from %s", fil.Format(pledge), fil.Format(c.cfg.maxFee), worker)
	if !o.Yes {
		if !confirm(o) {
			return &Outcome{Sector: n, State: "declined", Note: "nothing was sent", Warnings: warnings}, nil
		}
		// The answer may have taken minutes: the head has moved, the
		// deadline may have come too close, wdpost may have stopped.
		if out, err := c.recheck(ctx, o, b, dl, dirs, dir); err != nil {
			return nil, fmt.Errorf("since the question was asked: %w. Nothing was sent; run again", err)
		} else if out != nil {
			return out, nil
		}
	}

	rec = record{Miner: maddr.String(), SectorNumber: n, SealedCID: b.SealedCID, Deadline: dl, Expiration: exp, PledgeFIL: fil.Format(pledge)}
	res, l, err := c.ch.Push(ctx, chain.PushReq{
		From: worker, To: maddr, Method: actors.MethodProveCommitSectorsNI, Params: params,
		Value: pledge, MaxFee: c.cfg.maxFee,
		Record: func(id cid.Cid) error {
			rec.CID, rec.PushedAt = &id, c.now().UTC()
			return store.WriteJSON(c.recordPath(n), &rec)
		},
	})
	if err != nil {
		return nil, err
	}
	out, err := c.after(ctx, o, b, &rec, res, l)
	if out != nil {
		out.Warnings = warnings
	}
	return out, err
}

// checkChain makes sure the chain can still take the bundle's sector at head
// ts: its number is free and its ticket young enough. A sector that is on
// chain already is an outcome, not an error.
func (c *Committer) checkChain(ctx context.Context, o Options, b *bundle.Parsed, ts *lotus.TipSet) (*Outcome, error) {
	maddr, n := c.cfg.actor, b.SectorNumber
	info, err := c.ch.Node.StateSectorGetInfo(ctx, maddr, n)
	if err != nil {
		return nil, fmt.Errorf("checking the sector on chain: %w", err)
	}
	if info != nil {
		if info.SealedCID != b.Sealed {
			return nil, fmt.Errorf("sector number %d is on chain with another replica (%s)", n, info.SealedCID)
		}
		out := &Outcome{Sector: n, State: "already_active",
			Note: fmt.Sprintf("the sector is already on chain (since epoch %d); nothing was sent", info.Activation)}
		c.locate(ctx, o, out, ts)
		return out, nil
	}
	if used, err := c.ch.Node.StateMinerSectorAllocated(ctx, maddr, n); err != nil {
		return nil, fmt.Errorf("checking sector number %d: %w", n, err)
	} else if used {
		return nil, fmt.Errorf("sector number %d is already allocated on chain, to a sector that isn't this one", n)
	}
	// A commit of it may be on its way although no record says so: from a
	// push whose answer was lost, or whose record could not be written.
	if id, err := c.pendingCommit(ctx, n); err != nil {
		return nil, err
	} else if id.Defined() {
		return nil, fmt.Errorf("a commit of sector %d is in the node's message pool (%s), from a run that could not record it; nothing is sent while it may land. Run again later", n, id)
	}
	if b.SealRandEpoch >= ts.Height {
		return nil, fmt.Errorf("the seal ticket's epoch %d is not behind the chain head (%d): is this the right chain?", b.SealRandEpoch, ts.Height)
	}
	// Reckoned from the ticket's epoch, which the chain checks; the bundle's
	// own commit_before_epoch is only what the sealer told its operator.
	if before := bundle.CommitBefore(b.SealRandEpoch); ts.Height >= before {
		return nil, fmt.Errorf("too late: the seal ticket of epoch %d was good for a commit until epoch %d, the head is at %d", b.SealRandEpoch, before, ts.Height)
	}
	return nil, nil
}

// pendingCommit returns the CID of a ProveCommitSectorsNI message for sector
// n of our miner in the node's message pool, or Undef.
func (c *Committer) pendingCommit(ctx context.Context, n abi.SectorNumber) (cid.Cid, error) {
	pending, err := c.ch.Node.MpoolPending(ctx)
	if err != nil {
		return cid.Undef, fmt.Errorf("checking the node's message pool: %w", err)
	}
	for _, m := range pending {
		if m.Message.To != c.cfg.actor || m.Message.Method != actors.MethodProveCommitSectorsNI {
			continue
		}
		var p miner.ProveCommitSectorsNIParams
		if err := p.UnmarshalCBOR(bytes.NewReader(m.Message.Params)); err != nil {
			// Unreadable, so it can't be ruled out.
			return m.CID, nil
		}
		for _, sec := range p.Sectors {
			if sec.SectorNumber == n {
				return m.CID, nil
			}
		}
	}
	return cid.Undef, nil
}

// schedule reads the miner's proving deadlines as of head ts.
func (c *Committer) schedule(ctx context.Context, ts *lotus.TipSet) (schedule, error) {
	di, err := c.ch.Node.StateMinerProvingDeadline(ctx, c.cfg.actor, ts.Cids)
	if err != nil {
		return schedule{}, fmt.Errorf("proving deadline: %w", err)
	}
	if di == nil {
		return schedule{}, fmt.Errorf("the node has no proving deadline for %s", c.cfg.actor)
	}
	np, err := c.ch.NetworkParams(ctx)
	if err != nil {
		return schedule{}, fmt.Errorf("network params: %w", err)
	}
	return schedule{di: di, height: ts.Height, headTime: time.Unix(int64(ts.Blocks[0].Timestamp), 0), delay: time.Duration(np.BlockDelaySecs) * time.Second}, nil
}

// takes returns when deadline dl opens next, or an error if that is too soon
// for a message sent now to put a sector into it.
func (s schedule) takes(dl uint64) (abi.ChainEpoch, error) {
	open := s.nextOpen(dl)
	if latest := open - s.di.WPoStChallengeWindow - inclusionMargin; s.height >= latest {
		return 0, fmt.Errorf("deadline %d opens at epoch %d (%s): too soon. A deadline takes new sectors until %d epochs before it opens, and the message needs %d to land; pick a later one, or wait until it has closed",
			dl, open, s.at(open).Local().Format("15:04"), s.di.WPoStChallengeWindow, inclusionMargin)
	}
	return open, nil
}

// recheck repeats, after the question was answered, the checks whose answer
// time changes: the head and the sector on chain, the deadline's margin,
// wdpost, and that the files are still where they were found.
func (c *Committer) recheck(ctx context.Context, o Options, b *bundle.Parsed, dl uint64, dirs []string, dir string) (*Outcome, error) {
	ts, err := c.ch.CheckNode(ctx)
	if err != nil {
		return nil, err
	}
	if out, err := c.checkChain(ctx, o, b, ts); out != nil || err != nil {
		return out, err
	}
	sched, err := c.schedule(ctx, ts)
	if err != nil {
		return nil, err
	}
	if dl >= sched.di.WPoStPeriodDeadlines {
		return nil, fmt.Errorf("deadline %d: there are only %d", dl, sched.di.WPoStPeriodDeadlines)
	}
	if _, err := sched.takes(dl); err != nil {
		return nil, err
	}
	wdDirs, err := c.checkWdPoSt(ctx)
	if err != nil {
		return nil, err
	}
	if now, _ := c.sectorsDirs(Options{}, wdDirs); !slices.Equal(now, dirs) {
		return nil, fmt.Errorf("the sectors dirs to check changed (wdpost now searches %s)", strings.Join(now, ", "))
	}
	if got := (post.Sectors{Dirs: dirs}).Locate(b.SectorNumber); got != dir {
		return nil, fmt.Errorf("sector %d's files are no longer found in %s", b.SectorNumber, dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "sealed")); err != nil {
		return nil, fmt.Errorf("sector %d's sealed file is gone from %s", b.SectorNumber, dir)
	}
	return nil, nil
}

// after turns a pushed message's fate into the run's outcome and records it.
func (c *Committer) after(ctx context.Context, o Options, b *bundle.Parsed, rec *record, res *chain.Result, l *lotus.MsgLookup) (*Outcome, error) {
	out := &Outcome{Sector: b.SectorNumber, State: res.Status, Message: res, Deadline: &rec.Deadline}
	rec.Message = res
	switch {
	case l == nil && res.Status == chain.StatusDropped:
		rec.CID = nil
		out.Note = "the node lost the message before it landed; run again to send a new one"
	case l == nil:
		out.Note = "the message is not on chain yet; run again to keep waiting for it (no second one is sent)"
	case res.Status == chain.StatusFailed:
		rec.CID = nil
		out.Note = fmt.Sprintf("the message failed on chain with exit code %d; gas was paid, the pledge came back. Nothing was committed", *res.ExitCode)
	default:
		r, err := actors.DecodeBatchReturn(l.Receipt.Return)
		if err != nil {
			return nil, err
		}
		if r.SuccessCount != 1 {
			rec.CID = nil
			out.State, out.Note = chain.StatusFailed, "the message landed but the sector was not activated"
			break
		}
		rec.Done = true
		out.State = "committed"
		out.Note = "the sector is on chain; wdpost proves it when its deadline opens"
		if ts, err := c.ch.CheckNode(ctx); err == nil {
			c.locate(ctx, o, out, ts)
		}
	}
	if err := store.WriteJSON(c.recordPath(b.SectorNumber), rec); err != nil {
		// The outcome is returned with the error: it names the message,
		// which nothing on disk remembers now.
		return out, fmt.Errorf("message %s was pushed (%s), but recording that in %s failed: %w. Do not run again before that message has landed or the node has lost it: a second run would not know of it",
			res.CID, out.State, c.recordPath(b.SectorNumber), err)
	}
	return out, nil
}

// locate fills in where the chain put the sector and when that deadline
// opens. Best effort: the commit is done either way.
func (c *Committer) locate(ctx context.Context, o Options, out *Outcome, ts *lotus.TipSet) {
	loc, err := c.ch.Node.StateSectorPartition(ctx, c.cfg.actor, out.Sector)
	if err != nil {
		return
	}
	out.Deadline, out.Partition = &loc.Deadline, &loc.Partition
	di, err := c.ch.Node.StateMinerProvingDeadline(ctx, c.cfg.actor, ts.Cids)
	if err != nil || di == nil {
		return
	}
	np, err := c.ch.NetworkParams(ctx)
	if err != nil {
		return
	}
	s := schedule{di: di, height: ts.Height, headTime: time.Unix(int64(ts.Blocks[0].Timestamp), 0), delay: time.Duration(np.BlockDelaySecs) * time.Second}
	out.NextOpen = s.at(s.nextOpen(loc.Deadline)).UTC()
}

// schedule turns deadline indexes into epochs and wall-clock times.
type schedule struct {
	di       *dline.Info
	height   abi.ChainEpoch
	headTime time.Time
	delay    time.Duration
}

// nextOpen is the epoch at which deadline idx opens next: in this proving
// period, unless it has closed there already.
func (s schedule) nextOpen(idx uint64) abi.ChainEpoch {
	open := s.di.PeriodStart + abi.ChainEpoch(idx)*s.di.WPoStChallengeWindow
	if s.height >= open+s.di.WPoStChallengeWindow {
		open += s.di.WPoStProvingPeriod
	}
	return open
}

// at is the time of an epoch, reckoned from the head.
func (s schedule) at(e abi.ChainEpoch) time.Time {
	return s.headTime.Add(time.Duration(e-s.height) * s.delay)
}

// pickDeadline returns the deadline the sector goes into: the one named, the
// one open at the time of day asked for, or the configured one.
func (c *Committer) pickDeadline(o Options, s schedule) (uint64, error) {
	n := s.di.WPoStPeriodDeadlines
	switch {
	case o.Deadline != nil && o.OpenAt != "":
		return 0, errors.New("pass a deadline or a time of day, not both")
	case o.Deadline != nil:
		if *o.Deadline >= n {
			return 0, fmt.Errorf("deadline %d: there are only %d (0..%d)", *o.Deadline, n, n-1)
		}
		return *o.Deadline, nil
	case o.OpenAt != "":
		now := c.now()
		t, err := time.ParseInLocation("15:04", o.OpenAt, now.Location())
		if err != nil {
			return 0, fmt.Errorf("time of day %q: want HH:MM", o.OpenAt)
		}
		// The next time the clock shows it.
		want := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
		if !want.After(now) {
			want = want.AddDate(0, 0, 1)
		}
		period := time.Duration(s.di.WPoStProvingPeriod) * s.delay
		window := time.Duration(s.di.WPoStChallengeWindow) * s.delay
		for idx := uint64(0); idx < n; idx++ {
			open := s.at(s.nextOpen(idx))
			// Every opening of the deadline is a whole number of proving
			// periods from this one.
			since := want.Sub(open) % period
			if since < 0 {
				since += period
			}
			if since < window {
				return idx, nil
			}
		}
		return 0, fmt.Errorf("no deadline is open at %s", o.OpenAt)
	case c.cfg.ProvingDeadline != nil:
		if *c.cfg.ProvingDeadline >= n {
			return 0, fmt.Errorf("proving_deadline %d in the config: there are only %d (0..%d)", *c.cfg.ProvingDeadline, n, n-1)
		}
		return *c.cfg.ProvingDeadline, nil
	}
	return 0, errors.New("no deadline chosen: pass -deadline N or -open-at HH:MM, or set proving_deadline in the config")
}

// sectorsDirs returns the directories to look for the sector's files in:
// the ones wdpost searches, as its status lists them (this tool runs on
// wdpost's host, so its paths are ours). The config's sectors_dirs are only
// the fallback for a wdpost that doesn't list them, and whatever can't be
// checked as it should is said loudly.
func (c *Committer) sectorsDirs(o Options, wdDirs []string) (dirs []string, warnings []string) {
	warn := func(format string, args ...any) {
		w := fmt.Sprintf(format, args...)
		warnings = append(warnings, w)
		c.say(o, "WARNING: %s", w)
	}
	own := c.cfg.Storage.SectorsDirs
	if wdDirs == nil {
		warn("wdpost's status does not list its sectors dirs (\"sectors_dirs\" in its detail; an older wdpost?). The files are checked in this config's storage.sectors_dirs (%s) instead, which is only right if wdpost searches the same: a sector whose files wdpost can't find faults at its first deadline",
			strings.Join(own, ", "))
		return own, warnings
	}
	clean := func(in []string) []string {
		out := make([]string, len(in))
		for i, d := range in {
			out[i] = filepath.Clean(d)
		}
		return out
	}
	if a, b := clean(wdDirs), clean(own); !slices.Equal(a, b) {
		warn("wdpost searches %s for sectors, this config's storage.sectors_dirs names %s. The files are checked where wdpost looks", strings.Join(a, ", "), strings.Join(b, ", "))
	}
	return clean(wdDirs), warnings
}

// checkFiles makes sure the sector's files are where Window PoSt will look
// for them (dirs), complete and provable, and returns the sector's directory.
func (c *Committer) checkFiles(ctx context.Context, o Options, b *bundle.Parsed, ssize abi.SectorSize, dirs []string) (string, error) {
	n := b.SectorNumber
	sectors := post.Sectors{Dirs: dirs}
	dir := sectors.Locate(n)
	hint := fmt.Sprintf("; copy the sealer's sectors/%d/sealed and sectors/%d/cache to %s first", n, n, dir)
	st, err := os.Stat(filepath.Join(dir, "sealed"))
	if err != nil {
		return "", fmt.Errorf("sector %d's sealed file is in none of the sectors dirs (%s)%s", n, strings.Join(dirs, ", "), hint)
	}
	if st.Size() != int64(ssize) {
		return "", fmt.Errorf("%s is %d bytes, not the sector's %d: an unfinished copy?", filepath.Join(dir, "sealed"), st.Size(), ssize)
	}
	for _, f := range []string{"p_aux", "t_aux"} {
		if _, err := os.Stat(filepath.Join(dir, "cache", f)); err != nil {
			return "", fmt.Errorf("%s is missing%s", filepath.Join(dir, "cache", f), hint)
		}
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "cache", "sc-02-data-tree-r-last*.dat")); len(m) == 0 {
		return "", fmt.Errorf("%s holds no tree-r-last file%s", filepath.Join(dir, "cache"), hint)
	}
	req, err := sectors.Req(n, b.Sealed, false)
	if err != nil {
		return "", err
	}
	mid, err := address.IDFromAddress(c.cfg.actor)
	if err != nil {
		return "", err
	}
	c.say(o, "sector %d: checking that %s can be proven", n, dir)
	sn := uint64(n)
	j, err := c.jobs.Run(ctx, "fm-check", &sn, map[string]any{"post_proof": post.WindowProof(b.SealProof), "miner_id": mid, "sectors": []post.SectorReq{req}}, runner.PrioPoSt)
	if err != nil {
		return "", err
	}
	if j.State != runner.Done {
		return "", fmt.Errorf("checking the sector's files (job %s): %v", j.ID, j.Error)
	}
	var r struct {
		Sectors []struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		} `json:"sectors"`
	}
	if err := json.Unmarshal(j.Result, &r); err != nil {
		return "", err
	}
	if len(r.Sectors) != 1 || !r.Sectors[0].OK {
		why := "no answer for the sector"
		if len(r.Sectors) == 1 {
			why = r.Sectors[0].Error
		}
		return "", fmt.Errorf("the files in %s can't be proven with the bundle's CommR (%s): a wrong or damaged copy? Nothing was sent", dir, why)
	}
	return dir, nil
}

// checkWdPoSt is the commit guard, the same as the sealer's before a
// prove-commit: wdpost must be reachable, running, enabled and proving our
// miner. It returns the sectors dirs wdpost searches, or nil if its status
// doesn't say.
func (c *Committer) checkWdPoSt(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, err := c.wdpost.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("Window PoSt check failed, not committing (the new sector would fault at its first deadline): %w", err)
	}
	var d struct {
		Actor       string   `json:"actor"`
		Enabled     bool     `json:"enabled"`
		Running     bool     `json:"watcher_running"`
		SectorsDirs []string `json:"sectors_dirs"`
	}
	raw, err := json.Marshal(st.Detail)
	if err == nil {
		err = json.Unmarshal(raw, &d)
	}
	if err != nil {
		return nil, fmt.Errorf("wdpost status: %w", err)
	}
	const consequence = " before committing, or the new sector will fault at its first deadline"
	switch {
	case d.Actor != c.cfg.actor.String():
		return nil, fmt.Errorf("wdpost proves miner %q, not %s; fix its [miner] actor before committing", d.Actor, c.cfg.actor)
	case !d.Running:
		return nil, errors.New("the wdpost head watcher is not running; fix wdpost" + consequence)
	case !d.Enabled:
		return nil, errors.New("Window PoSt is paused in wdpost; resume it" + consequence)
	case !st.Healthy:
		return nil, fmt.Errorf("wdpost reports problems (%s); fix them%s", strings.Join(st.Problems, "; "), consequence)
	}
	if len(d.SectorsDirs) == 0 {
		return nil, nil
	}
	return d.SectorsDirs, nil
}

func confirm(o Options) bool {
	if o.In == nil {
		return false
	}
	if o.Out != nil {
		fmt.Fprintln(o.Out, Experimental)
		fmt.Fprint(o.Out, "Send the commit? [y/N] ")
	}
	line, _ := bufio.NewReader(o.In).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

func sizeString(s abi.SectorSize) string {
	v := new(big.Int).SetUint64(uint64(s))
	for _, u := range []string{"B", "KiB", "MiB", "GiB"} {
		if v.Cmp(big.NewInt(1024)) < 0 || u == "GiB" {
			return v.String() + " " + u
		}
		v.Rsh(v, 10)
	}
	return v.String()
}
