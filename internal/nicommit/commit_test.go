package nicommit

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"
	"github.com/filecoin-project/go-state-types/dline"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/control"
	"github.com/dire-states/filharmony-common/store"
	"github.com/dire-states/filharmony-common/testchain"
	"github.com/dire-states/filharmony-nisealer/internal/bundle"
)

const (
	seal2KNI = abi.RegisteredSealProof_StackedDrg2KiBV1_2_Feat_NiPoRep
	sectorN  = abi.SectorNumber(100000)
)

// env is a commit tool on a fake chain, with a stub wdpost and one sector
// copied into its sectors dir.
type env struct {
	t      *testing.T
	f      *testchain.Fake
	c      *Committer
	wd     map[string]any // the stub wdpost's status detail
	dir    string         // the sector's directory
	bundle string
	check  string // the fm-check stand-in
}

func newEnv(t *testing.T) *env {
	t.Helper()
	f := testchain.New(t)
	// Height 2000 is in deadline 16 of the period that started at 1040.
	f.DI = &dline.Info{CurrentEpoch: 2000, PeriodStart: 1040, Index: 16, Open: 2000, Close: 2060,
		WPoStPeriodDeadlines: 48, WPoStProvingPeriod: 2880, WPoStChallengeWindow: 60, WPoStChallengeLookback: 20, FaultDeclarationCutoff: 70}
	e := &env{t: t, f: f, wd: map[string]any{"actor": "t01001", "enabled": true, "watcher_running": true}}

	wds := control.NewServer("wdpost", "", "test", "wd-token")
	wds.Health = func(context.Context) ([]string, any) { return nil, e.wd }
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = wds.Serve(ctx, l) }()
	t.Cleanup(cancel)

	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	sectors := filepath.Join(root, "sectors")
	e.dir = filepath.Join(sectors, "100000")
	if err := os.MkdirAll(filepath.Join(e.dir, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	e.check = filepath.Join(bin, "fm-check")
	e.setCheck(`{"ok":true,"sectors":[{"sector_number":100000,"ok":true}]}`)
	e.write("sealed", make([]byte, 2048))
	for _, n := range []string{"cache/p_aux", "cache/t_aux", "cache/sc-02-data-tree-r-last.dat"} {
		e.write(n, []byte("x"))
	}

	one := big.NewInt(1_000_000)
	cfg := &Config{StateDir: filepath.Join(root, "state"),
		Storage: StorageConfig{SectorsDirs: []string{filepath.Join(root, "elsewhere"), sectors}, BinDir: bin, ParamsDir: root, ParentsDir: root},
		Limits:  LimitsConfig{SectorLifetimeDays: 540},
		actor:   f.Miner, maxPledge: one, maxFee: one}
	ch := &chain.Chain{Node: f.Client(), Network: testchain.Network, Version: testchain.Version, WaitTimeout: 5 * time.Second, Confidence: 1, Now: time.Now}
	ch.SetActor(f.Miner)
	e.c, err = New(cfg, ch, control.NewClient("wdpost", "http://"+l.Addr().String(), "wd-token"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.c.Close)

	e.bundle = filepath.Join(root, bundle.FileName)
	e.writeBundle(func(*bundle.Bundle) {})
	return e
}

func (e *env) write(name string, data []byte) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, name), data, 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) setCheck(answer string) {
	e.t.Helper()
	if err := os.WriteFile(e.check, []byte("#!/bin/sh\ncat > \"$0.req\"\necho '"+answer+"'\n"), 0o755); err != nil {
		e.t.Fatal(err)
	}
}

// writeBundle writes the sector's commit.json, changed by mod.
func (e *env) writeBundle(mod func(*bundle.Bundle)) {
	e.t.Helper()
	address.CurrentNetwork = address.Testnet
	commR := hex.EncodeToString(testchain.Rand32("r"))
	sealed, err := bundle.SealedCID(commR)
	if err != nil {
		e.t.Fatal(err)
	}
	b := &bundle.Bundle{V: bundle.Version, Network: testchain.Network, Miner: "t01001", SectorNumber: sectorN, SealProof: seal2KNI,
		CommR: commR, SealedCID: sealed.String(), Ticket: hex.EncodeToString(testchain.Rand32("t")),
		SealRandEpoch: 1100, CommitBefore: bundle.CommitBefore(1100), Proof: "AQID", CreatedAt: time.Now().UTC()}
	mod(b)
	// Past bundle.Write's checks: a test may want a bundle they would refuse.
	if err := store.WriteJSON(e.bundle, b); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) commit(deadline uint64) (*Outcome, error) {
	return e.c.Commit(context.Background(), Options{BundlePath: e.bundle, Deadline: &deadline, Yes: true})
}

// refused runs a commit that must fail with want in its error, and without a
// message.
func (e *env) refused(deadline uint64, want string) {
	e.t.Helper()
	before := e.f.NumPushed()
	out, err := e.commit(deadline)
	if err == nil || !strings.Contains(err.Error(), want) {
		e.t.Fatalf("want an error with %q, got %+v, %v", want, out, err)
	}
	if e.f.NumPushed() != before {
		e.t.Fatalf("a message was pushed although the commit was refused (%v)", err)
	}
}

func TestCommit(t *testing.T) {
	e := newEnv(t)
	out, err := e.commit(30)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != "committed" || out.Message == nil || out.Message.Status != chain.StatusIncluded || e.f.NumPushed() != 1 {
		t.Fatalf("%+v", out)
	}
	m := e.f.LastPushed()
	if m.Method != actors.MethodProveCommitSectorsNI || m.To != e.f.Miner || m.Value.Int64() != 5000 {
		t.Fatalf("message: %+v", m)
	}
	var p miner.ProveCommitSectorsNIParams
	if err := p.UnmarshalCBOR(bytes.NewReader(m.Params)); err != nil {
		t.Fatal(err)
	}
	s := p.Sectors[0]
	if len(p.Sectors) != 1 || s.SectorNumber != sectorN || s.SealingNumber != sectorN || s.SealerID != 1001 || s.SealRandEpoch != 1100 ||
		s.Expiration != 2000+540*builtin.EpochsInDay || p.ProvingDeadline != 30 || p.SealProofType != seal2KNI ||
		p.AggregateProofType != abi.RegisteredAggregationProof_SnarkPackV2 || !p.RequireActivationSuccess || string(p.AggregateProof) != "\x01\x02\x03" {
		t.Fatalf("params: %+v", p)
	}
	e.f.Lock()
	dl, active := e.f.NIDeadline[sectorN], e.f.Active[sectorN]
	e.f.Unlock()
	if dl != 30 || active == nil {
		t.Fatalf("on chain: deadline %d, %+v", dl, active)
	}
	// The copy was checked with the bundle's CommR, where PoSt will find it.
	req, err := os.ReadFile(e.check + ".req")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"post_proof":10`, `"miner_id":1001`, hex.EncodeToString(testchain.Rand32("r")), filepath.Join(e.dir, "sealed"), filepath.Join(e.dir, "cache")} {
		if !strings.Contains(string(req), want) {
			t.Fatalf("fm-check request lacks %s: %s", want, req)
		}
	}

	// Again: the sector is found on chain and nothing is sent.
	out, err = e.commit(30)
	if err != nil || out.State != "already_active" || e.f.NumPushed() != 1 {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestRefusals(t *testing.T) {
	e := newEnv(t)

	// The deadline: the open one (16), the next (17) and one out of range
	// are refused; 18 opens at 2120, which leaves 50 epochs.
	e.refused(16, "too soon")
	e.refused(17, "too soon")
	e.refused(48, "only 48")
	if _, err := e.c.Commit(context.Background(), Options{BundlePath: e.bundle, Yes: true}); err == nil || !strings.Contains(err.Error(), "no deadline chosen") {
		t.Fatalf("no deadline: %v", err)
	}
	// A deadline that has closed opens again a period later and is fine.
	if s := (schedule{di: e.f.DI, height: 2000}); s.nextOpen(15) != 1040+15*60+2880 || s.nextOpen(16) != 2000 || s.nextOpen(18) != 2120 {
		t.Fatalf("next openings: %d %d %d", s.nextOpen(15), s.nextOpen(16), s.nextOpen(18))
	}

	// The files.
	e.setCheck(`{"ok":true,"sectors":[{"sector_number":100000,"ok":false,"error":"bad replica"}]}`)
	e.refused(30, "bad replica")
	e.setCheck(`{"ok":true,"sectors":[{"sector_number":100000,"ok":true}]}`)
	e.write("sealed", make([]byte, 1000))
	e.refused(30, "unfinished copy")
	e.write("sealed", make([]byte, 2048))
	if err := os.Remove(filepath.Join(e.dir, "cache", "p_aux")); err != nil {
		t.Fatal(err)
	}
	e.refused(30, "p_aux is missing")
	e.write("cache/p_aux", []byte("x"))
	if err := os.Rename(e.dir, e.dir+".away"); err != nil {
		t.Fatal(err)
	}
	e.refused(30, "in none of the sectors dirs")
	if err := os.Rename(e.dir+".away", e.dir); err != nil {
		t.Fatal(err)
	}

	// Window PoSt.
	e.wd["enabled"] = false
	e.refused(30, "paused")
	e.wd["enabled"], e.wd["actor"] = true, "t01009"
	e.refused(30, "wdpost proves miner")
	e.wd["actor"] = "t01001"

	// The bundle.
	e.writeBundle(func(b *bundle.Bundle) { b.Miner = "t01009" })
	e.refused(30, "sealed for miner")
	e.writeBundle(func(b *bundle.Bundle) { b.Network = "othernet" })
	e.refused(30, "sealed for network")
	e.writeBundle(func(b *bundle.Bundle) { b.SealRandEpoch = 2000 })
	e.refused(30, "not behind the chain head")
	e.writeBundle(func(b *bundle.Bundle) { b.SealProof = 5 })
	e.refused(30, "not a non-interactive PoRep")
	e.writeBundle(func(b *bundle.Bundle) { b.SealedCID = testchain.CommR("other").String() })
	e.refused(30, "does not belong to comm_r")
	e.writeBundle(func(*bundle.Bundle) {})

	// The pledge cap.
	e.c.cfg.maxPledge = big.NewInt(4999)
	e.refused(30, "above the limit")
	e.c.cfg.maxPledge = big.NewInt(5000)

	// The number on chain with another replica.
	e.f.Lock()
	e.f.Active[sectorN] = &miner.SectorOnChainInfo{SectorNumber: sectorN, SealedCID: testchain.CommR("other")}
	e.f.Unlock()
	e.refused(30, "another replica")
	e.f.Lock()
	delete(e.f.Active, sectorN)
	e.f.Unlock()

	// Asked, and answered no.
	var asked bytes.Buffer
	out, err := e.c.Commit(context.Background(), Options{BundlePath: e.bundle, Deadline: new(uint64(30)), Out: &asked, In: strings.NewReader("n\n")})
	if err != nil || out.State != "declined" || e.f.NumPushed() != 0 || !strings.Contains(asked.String(), "deadline     30") {
		t.Fatalf("%+v %v\n%s", out, err, asked.String())
	}

	// After all that it still goes through.
	if out, err := e.commit(30); err != nil || out.State != "committed" {
		t.Fatalf("%+v %v", out, err)
	}
}

// A message that hasn't landed is waited for by the next run, never sent a
// second time; one the node lost is sent anew.
func TestPendingAndDropped(t *testing.T) {
	e := newEnv(t)
	e.f.Lock()
	e.f.Hold = true
	e.f.Unlock()

	out, err := e.commit(30)
	if err != nil || out.State != chain.StatusPending || e.f.NumPushed() != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	first := e.f.LastCID()
	// A run with other arguments still only waits.
	out, err = e.commit(31)
	if err != nil || out.State != chain.StatusPending || e.f.NumPushed() != 1 || *out.Deadline != 30 {
		t.Fatalf("%+v %v", out, err)
	}

	e.f.Drop(first)
	out, err = e.commit(31)
	if err != nil || out.State != chain.StatusPending || e.f.NumPushed() != 2 || *out.Deadline != 31 {
		t.Fatalf("after the drop: %+v %v", out, err)
	}
	e.f.Land(e.f.LastCID())
	out, err = e.commit(40)
	if err != nil || out.State != "committed" || e.f.NumPushed() != 2 {
		t.Fatalf("after landing: %+v %v", out, err)
	}
	e.f.Lock()
	dl := e.f.NIDeadline[sectorN]
	e.f.Unlock()
	if dl != 31 {
		t.Fatalf("deadline %d on chain, want 31", dl)
	}
}

// A message that fails on chain commits nothing, and the next run may try
// again.
func TestFailedOnChain(t *testing.T) {
	e := newEnv(t)
	e.f.Lock()
	e.f.ExitCode = 16
	e.f.Unlock()
	out, err := e.commit(30)
	if err != nil || out.State != chain.StatusFailed || !strings.Contains(out.Note, "exit code 16") {
		t.Fatalf("%+v %v", out, err)
	}
	e.f.Lock()
	e.f.ExitCode = 0
	e.f.Unlock()
	if out, err := e.commit(30); err != nil || out.State != "committed" || e.f.NumPushed() != 2 {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestOpenAt(t *testing.T) {
	e := newEnv(t)
	loc := time.FixedZone("test", 3600)
	now := time.Date(2026, 11, 27, 8, 0, 0, 0, loc)
	e.c.now = func() time.Time { return now }
	// The head (epoch 2000) is a second old; epochs are 30 s.
	s := schedule{di: e.f.DI, height: 2000, headTime: now.Add(-time.Second), delay: 30 * time.Second}
	pick := func(at string) uint64 {
		t.Helper()
		dl, err := e.c.pickDeadline(Options{OpenAt: at}, s)
		if err != nil {
			t.Fatal(err)
		}
		return dl
	}
	// Deadline 20 opens 240 epochs after the head: at 09:59:59, for half an hour.
	if dl := pick("10:05"); dl != 20 {
		t.Fatalf("10:05 is in deadline %d, want 20", dl)
	}
	if dl := pick("10:35"); dl != 21 {
		t.Fatalf("10:35 is in deadline %d, want 21", dl)
	}
	// 07:45 has passed today: tomorrow's is meant, in deadline 15, which
	// closed 15 minutes ago and opens again a proving period (a day) later.
	if dl := pick("07:45"); dl != 15 {
		t.Fatalf("07:45 is in deadline %d, want 15", dl)
	}
	// The deadline open right now.
	if dl := pick("08:10"); dl != 16 {
		t.Fatalf("08:10 is in deadline %d, want 16", dl)
	}
	if _, err := e.c.pickDeadline(Options{OpenAt: "25:00"}, s); err == nil {
		t.Fatal("25:00 accepted")
	}
	both := uint64(3)
	if _, err := e.c.pickDeadline(Options{OpenAt: "10:05", Deadline: &both}, s); err == nil {
		t.Fatal("a deadline and a time of day together accepted")
	}
	// The config's deadline is the fallback.
	e.c.cfg.ProvingDeadline = new(uint64(7))
	if dl, err := e.c.pickDeadline(Options{}, s); err != nil || dl != 7 {
		t.Fatalf("%d %v", dl, err)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(testchain.RepoRoot(t), "conf", "nicommit.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	// The example names no miner; give it one.
	data = bytes.Replace(data, []byte("t0XXXX"), []byte("t01234"), 1)
	p := filepath.Join(dir, "nicommit.toml")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.actor != testchain.MustAddr("t01234") || cfg.StateDir != filepath.Join(dir, "nicommit-state") || cfg.ProvingDeadline != nil ||
		len(cfg.Storage.SectorsDirs) != 1 || !filepath.IsAbs(cfg.Storage.SectorsDirs[0]) || cfg.Limits.SectorLifetimeDays != 540 ||
		cfg.WdPoSt.TokenFile != filepath.Join(dir, "../../run/tokens/wdpost") {
		t.Fatalf("%+v", cfg)
	}
	short := strings.Replace(string(data), "sector_lifetime_days = 540", "sector_lifetime_days = 180", 1)
	if err := os.WriteFile(p, []byte(short), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err == nil {
		t.Fatal("a lifetime of exactly the chain's minimum was accepted")
	}
}
