package nisealer

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/abi"
	"github.com/filecoin-project/go-state-types/builtin/v19/miner"

	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/testchain"
	"github.com/dire-states/filharmony-nisealer/internal/bundle"
)

const seal2KNI = abi.RegisteredSealProof_StackedDrg2KiBV1_2_Feat_NiPoRep

var (
	testCommD = hex.EncodeToString(testchain.Rand32("d"))
	testCommR = hex.EncodeToString(testchain.Rand32("r"))
)

// fakeTasks writes stand-ins for the fm-* binaries into a new bin dir. fm-pc1
// remembers the ticket it was given, so fm-c2 can answer for it as the real
// one does; fm-c1 refuses a seed, which a non-interactive PoRep must not get.
func fakeTasks(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	for name, body := range map[string]string{
		"fm-ap":  `cat >/dev/null; echo '{"ok":true,"comm_d":"` + testCommD + `","sector_size":2048}'`,
		"fm-pc1": `req=$(cat); printf %s "$req" | sed 's/.*"ticket":"\([0-9a-f]*\)".*/\1/' > "$0.ticket"; echo '{"ok":true}'`,
		"fm-pc2": `cat >/dev/null; if [ -e "$0.fail" ]; then echo '{"ok":false,"error":{"kind":"failed","message":"no space"}}'; exit 1; fi
echo '{"ok":true,"comm_r":"` + testCommR + `","comm_d":"` + testCommD + `"}'`,
		"fm-c1":       `req=$(cat); case "$req" in *'"seed"'*) echo '{"ok":false,"error":{"kind":"bad_request","message":"seed"}}'; exit 1;; esac; echo '{"ok":true}'`,
		"fm-c2":       `cat >/dev/null; echo '{"ok":true,"proof":"AQID","verified":true,"comm_r":"` + testCommR + `","seed":"` + niSeed + `","ticket":"'"$(cat "$(dirname "$0")/fm-pc1.ticket")"'"}'`,
		"fm-finalize": `cat >/dev/null; echo '{"ok":true,"freed_bytes":0}'`,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

type testOpts struct {
	bin    string
	lo, hi abi.SectorNumber
	max    int
	proofs bool // real params dir
}

// newTestService starts a sealer on a new data dir; f may be nil for one
// without a node.
func newTestService(t *testing.T, f *testchain.Fake, o testOpts) *service {
	t.Helper()
	address.CurrentNetwork = address.Testnet
	dir := t.TempDir()
	if o.bin == "" {
		o.bin = fakeTasks(t)
	}
	if o.hi == 0 {
		o.lo, o.hi = 100, 199
	}
	if o.max == 0 {
		o.max = 4
	}
	params := dir
	if o.proofs {
		params = testchain.ParamsDir(t)
	}
	cfg := &Config{
		Name: "test", Network: testchain.Network, SectorNumbers: "x",
		Miner:   MinerConfig{Actor: "t01001", SealProof: seal2KNI},
		Storage: StorageConfig{DataDir: dir, BinDir: o.bin, ParamsDir: params, ParentsDir: filepath.Join(dir, "parents")},
		Limits:  LimitsConfig{MaxSectors: o.max},
		actor:   testchain.MustAddr("t01001"), rangeLo: o.lo, rangeHi: o.hi,
	}
	var ch *chain.Chain
	if f != nil {
		ch = &chain.Chain{Node: f.Client(), Network: testchain.Network, Version: testchain.Version, WaitTimeout: 10 * time.Second, Confidence: 1, Now: time.Now}
		ch.SetActor(cfg.actor)
	}
	s, err := newService(cfg, ch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s
}

// settle waits until no job runs for sector n and no step is about to start.
func settle(t *testing.T, s *service, n abi.SectorNumber, timeout time.Duration) *sector {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		sec := *s.sectors[n]
		_, busy := s.busy[n]
		s.mu.Unlock()
		if sec.Job == "" && !busy && (sec.State == stReady || sec.LastError != nil) {
			return &sec
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the sector did not settle")
	return nil
}

func mustReady(t *testing.T, s *service, n abi.SectorNumber) *sector {
	t.Helper()
	sec := settle(t, s, n, time.Minute)
	if sec.State != stReady {
		t.Fatalf("sector %d is %s: %+v", n, sec.State, sec.LastError)
	}
	return sec
}

func TestPipelineWritesBundle(t *testing.T) {
	f := testchain.New(t)
	s := newTestService(t, f, testOpts{})
	v, err := s.sectorCreate(context.Background(), createInput{})
	if err != nil {
		t.Fatal(err)
	}
	// The ticket is drawn one finality behind the head.
	if v.Number != 100 || v.TicketEpoch != 2000-miner.ChainFinality || v.TicketSource != "node" {
		t.Fatalf("%+v", v.sector)
	}
	sec := mustReady(t, s, 100)

	p := s.paths(100)
	b, err := bundle.Read(p.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	if b.MinerAddr != testchain.MustAddr("t01001") || b.Network != testchain.Network || b.SectorNumber != 100 || b.SealProof != seal2KNI ||
		b.CommR != testCommR || b.Ticket != sec.Ticket || b.SealRandEpoch != sec.TicketEpoch || string(b.ProofRaw) != "\x01\x02\x03" ||
		b.CommitBefore != bundle.CommitBefore(sec.TicketEpoch) || b.CommitBefore <= b.SealRandEpoch {
		t.Fatalf("bundle: %+v", b.Bundle)
	}
	st, err := s.sectorStatus(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if st.Bundle != p.Bundle || !strings.Contains(st.Next, "filharmony-nicommit") || st.Proof != "" || st.OnChain != nil {
		t.Fatalf("status: %+v", st)
	}

	// Once committed (by nicommit, elsewhere), the status says so.
	sealed, _ := bundle.SealedCID(testCommR)
	f.Lock()
	f.Active[100] = &miner.SectorOnChainInfo{SectorNumber: 100, SealedCID: sealed, Activation: 2010}
	f.Unlock()
	st, err = s.sectorStatus(context.Background(), 100)
	if err != nil || st.OnChain == nil || !st.OnChain.Committed || st.OnChain.Activation != 2010 || !strings.Contains(st.Next, "ni_sector_remove") {
		t.Fatalf("committed status: %+v %v", st, err)
	}
	if rows := s.sectorList(context.Background()); len(rows) != 1 || rows[0].OnChain == nil || !rows[0].OnChain.Committed || !strings.Contains(rows[0].Next, "committed") {
		t.Fatalf("committed list: %+v", rows)
	}
	// The number holding another replica.
	other, _ := bundle.SealedCID(hex.EncodeToString(testchain.Rand32("other")))
	f.Lock()
	f.Active[100] = &miner.SectorOnChainInfo{SectorNumber: 100, SealedCID: other}
	f.Unlock()
	if st, err = s.sectorStatus(context.Background(), 100); err != nil || st.OnChain == nil || !st.OnChain.OtherReplica || !strings.Contains(st.Next, "another replica") {
		t.Fatalf("other replica: %+v %v", st, err)
	}
	f.Lock()
	delete(f.Active, 100)
	f.Unlock()
	if _, err := s.sectorResume(100); err == nil {
		t.Fatal("a ready sector was resumed")
	}
	// Removed after the hand-over: still looked up, and said to be handed over.
	if _, err := s.sectorRemove(100); err != nil {
		t.Fatal(err)
	}
	if st, err = s.sectorStatus(context.Background(), 100); err != nil || st.OnChain != nil || st.Next != "nothing: removed" {
		t.Fatalf("removed, not on chain: %+v %v", st, err)
	}
	f.Lock()
	f.Active[100] = &miner.SectorOnChainInfo{SectorNumber: 100, SealedCID: sealed, Activation: 2010}
	f.Unlock()
	if st, err = s.sectorStatus(context.Background(), 100); err != nil || st.State != stRemoved || st.OnChain == nil || !st.OnChain.Committed || !strings.Contains(st.Next, "handed over") {
		t.Fatalf("removed, handed over: %+v %v", st, err)
	}
	if rows := s.sectorList(context.Background()); len(rows) != 1 || rows[0].OnChain == nil || !strings.Contains(rows[0].Next, "handed over") {
		t.Fatalf("removed, handed over list: %+v", rows)
	}
	// Nothing reached the chain.
	if n := f.NumPushed(); n != 0 {
		t.Fatalf("%d messages pushed", n)
	}
}

func TestTicketWithoutNode(t *testing.T) {
	s := newTestService(t, nil, testOpts{})
	ctx := context.Background()
	if _, err := s.sectorCreate(ctx, createInput{}); err == nil || !strings.Contains(err.Error(), "ticket") {
		t.Fatalf("created without a ticket or a node: %v", err)
	}
	epoch := int64(1234)
	for _, in := range []createInput{
		{Ticket: strings.Repeat("ab", 32)},                      // no epoch
		{TicketEpoch: &epoch},                                   // no ticket
		{Ticket: "abcd", TicketEpoch: &epoch},                   // too short
		{Ticket: strings.Repeat("zz", 32), TicketEpoch: &epoch}, // not hex
	} {
		if _, err := s.sectorCreate(ctx, in); err == nil {
			t.Fatalf("accepted %+v", in)
		}
	}
	ticket := strings.Repeat("ab", 32)
	v, err := s.sectorCreate(ctx, createInput{Ticket: "0x" + strings.ToUpper(ticket), TicketEpoch: &epoch})
	if err != nil {
		t.Fatal(err)
	}
	sec := mustReady(t, s, v.Number)
	if sec.Ticket != ticket || sec.TicketEpoch != 1234 || sec.TicketSource != "input" {
		t.Fatalf("%+v", sec)
	}
	b, err := bundle.Read(s.paths(v.Number).Bundle)
	if err != nil {
		t.Fatal(err)
	}
	if b.Ticket != ticket || b.SealRandEpoch != 1234 {
		t.Fatalf("bundle: %+v", b.Bundle)
	}
}

// With a node, a ticket passed in must be the chain's: a wrong one would only
// show when the finished sector is refused.
func TestTicketCheckedAgainstNode(t *testing.T) {
	f := testchain.New(t)
	s := newTestService(t, f, testOpts{})
	ctx := context.Background()
	epoch := int64(1500)
	if _, err := s.sectorCreate(ctx, createInput{Ticket: strings.Repeat("ab", 32), TicketEpoch: &epoch}); err == nil || !strings.Contains(err.Error(), "different seal ticket") {
		t.Fatalf("wrong ticket: %v", err)
	}
	right, err := s.drawTicket(ctx, 1500)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.sectorCreate(ctx, createInput{Ticket: right, TicketEpoch: &epoch}); err != nil {
		t.Fatal(err)
	}
	future := int64(2000)
	if _, err := s.sectorCreate(ctx, createInput{Ticket: right, TicketEpoch: &future}); err == nil {
		t.Fatal("a ticket epoch at the head was accepted")
	}
	mustReady(t, s, 100)
}

func TestFailedStepResumes(t *testing.T) {
	bin := fakeTasks(t)
	fail := filepath.Join(bin, "fm-pc2.fail")
	if err := os.WriteFile(fail, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f := testchain.New(t)
	s := newTestService(t, f, testOpts{bin: bin})
	if _, err := s.sectorCreate(context.Background(), createInput{}); err != nil {
		t.Fatal(err)
	}
	sec := settle(t, s, 100, time.Minute)
	if sec.State != stPC1Done || sec.LastError == nil || sec.LastError.Step != "pc2" || !strings.Contains(sec.LastError.Message, "no space") {
		t.Fatalf("%s %+v", sec.State, sec.LastError)
	}
	if _, err := os.Stat(s.paths(100).Bundle); err == nil {
		t.Fatal("a bundle was written for an unfinished sector")
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sectorResume(100); err != nil {
		t.Fatal(err)
	}
	if sec := mustReady(t, s, 100); sec.LastError != nil {
		t.Fatalf("%+v", sec.LastError)
	}
}

// A restart finds the sector where its last finished step left it.
func TestRestartResumes(t *testing.T) {
	bin := fakeTasks(t)
	fail := filepath.Join(bin, "fm-pc2.fail")
	if err := os.WriteFile(fail, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestService(t, testchain.New(t), testOpts{bin: bin})
	if _, err := s.sectorCreate(context.Background(), createInput{}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, 100, time.Minute)
	s.close()
	_ = os.Remove(fail)

	// A second daemon on the data dir is refused while the first holds it.
	s1, err := newService(s.cfg, s.ch)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.close()
	if _, err := newService(s.cfg, s.ch); err == nil {
		t.Fatal("a second daemon opened the data dir")
	}
	if _, err := s1.sectorResume(100); err != nil {
		t.Fatal(err)
	}
	mustReady(t, s1, 100)
}

func TestSectorNumbers(t *testing.T) {
	f := testchain.New(t)
	f.Lock()
	f.Active[100] = &miner.SectorOnChainInfo{SectorNumber: 100}
	f.Active[150] = &miner.SectorOnChainInfo{SectorNumber: 150}
	f.Unlock()
	s := newTestService(t, f, testOpts{lo: 100, hi: 160, max: 3})
	ctx := context.Background()

	// 100 is allocated on chain: the next free one is taken.
	v, err := s.sectorCreate(ctx, createInput{})
	if err != nil || v.Number != 101 {
		t.Fatalf("%+v %v", v, err)
	}
	mustReady(t, s, 101)
	for _, n := range []uint64{99, 161, 101, 150} { // out of range twice, used here, allocated on chain
		if _, err := s.sectorCreate(ctx, createInput{SectorNumber: &n}); err == nil {
			t.Fatalf("sector number %d accepted", n)
		}
	}
	n := uint64(120)
	if v, err = s.sectorCreate(ctx, createInput{SectorNumber: &n}); err != nil || v.Number != 120 {
		t.Fatalf("%+v %v", v, err)
	}
	mustReady(t, s, 120)

	// A removed sector frees its place but not its number.
	rm, err := s.sectorRemove(120)
	if err != nil || rm.State != stRemoved {
		t.Fatalf("%+v %v", rm, err)
	}
	p := s.paths(120)
	for _, f := range []string{p.Sealed, p.Cache, p.Bundle} {
		if _, err := os.Stat(f); err == nil {
			t.Fatalf("%s survived the removal", f)
		}
	}
	if _, err := s.sectorCreate(ctx, createInput{SectorNumber: &n}); err == nil {
		t.Fatal("a removed sector's number was sealed again")
	}
	if v, err = s.sectorCreate(ctx, createInput{}); err != nil || v.Number != 121 {
		t.Fatalf("%+v %v", v, err)
	}
	mustReady(t, s, 121)
	if v, err = s.sectorCreate(ctx, createInput{}); err != nil || v.Number != 122 {
		t.Fatalf("%+v %v", v, err)
	}
	mustReady(t, s, 122)
	// Three live sectors: the limit.
	if _, err := s.sectorCreate(ctx, createInput{}); err == nil || !strings.Contains(err.Error(), "max_sectors") {
		t.Fatalf("over the limit: %v", err)
	}
	rows := s.sectorList(ctx)
	if len(rows) != 4 || rows[0].Number != 101 || rows[1].State != stRemoved || rows[1].CommitBefore != 0 || rows[3].CommitBefore == 0 {
		t.Fatalf("%+v", rows)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(testchain.RepoRoot(t), "conf", "nisealer.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "nisealer.toml")
	// The example names no miner: its placeholder is refused as it is.
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "miner.actor") {
		t.Fatalf("the placeholder actor: %v", err)
	}
	if err := os.WriteFile(p, bytes.Replace(data, []byte("t0XXXX"), []byte("t01234"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.rangeLo != 100000 || cfg.rangeHi != 199999 || cfg.Miner.SealProof != 17 || cfg.Network != "dragonfly" || cfg.Node == nil ||
		cfg.actor != testchain.MustAddr("t01234") || cfg.Control.TokenFile != filepath.Join(dir, "../../run/tokens/nisealer") || cfg.Name != "ni-host1" {
		t.Fatalf("%+v", cfg)
	}

	// Without [node] the network must be named, and only NI proof types do.
	write := func(body string) error {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(p)
		return err
	}
	const tail = `
[storage]
data_dir = "data"
bin_dir = "bin"
params_dir = "params"
[control]
token_file = "token"
`
	head := func(network string, proof int) string {
		return fmt.Sprintf("name = \"x\"\n%ssector_numbers = \"1-2\"\n[miner]\nactor = \"t01234\"\nseal_proof = %d\n", network, proof)
	}
	if err := write(head("", 17) + tail); err == nil {
		t.Fatal("no network and no node accepted")
	}
	if err := write(head("network = \"dragonfly\"\n", 7) + tail); err == nil {
		t.Fatal("an interactive seal proof accepted")
	}
	if err := write(head("network = \"dragonfly\"\n", 17) + tail); err != nil {
		t.Fatal(err)
	}
}

// The real fm-* binaries seal a 2KiB sector with a non-interactive PoRep.
func TestSectorLifecycle(t *testing.T) {
	testchain.NeedProofs(t)
	if _, err := os.Stat(filepath.Join(testchain.ParamsDir(t), srsFile)); err != nil {
		t.Skip(srsFile + " missing: fetch it into filharmony/run/params")
	}
	f := testchain.New(t)
	s := newTestService(t, f, testOpts{bin: testchain.TaskBinDir(t), proofs: true})
	if problems, _ := s.health(context.Background()); len(problems) != 0 {
		t.Fatalf("health: %v", problems)
	}
	if _, err := s.sectorCreate(context.Background(), createInput{}); err != nil {
		t.Fatal(err)
	}
	sec := settle(t, s, 100, 20*time.Minute)
	if sec.State != stReady {
		t.Fatalf("sector is %s: %+v", sec.State, sec.LastError)
	}
	p := s.paths(100)
	b, err := bundle.Read(p.Bundle)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.ProofRaw) == 0 || b.CommR != sec.CommR {
		t.Fatalf("bundle: %+v", b.Bundle)
	}
	// Finalized: the replica and what PoSt needs stay, the rest is gone.
	for _, f := range []string{p.Sealed, filepath.Join(p.Cache, "p_aux"), filepath.Join(p.Cache, "t_aux")} {
		if _, err := os.Stat(f); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{p.Unsealed, p.PC1, p.C1} {
		if _, err := os.Stat(f); err == nil {
			t.Fatalf("%s survived finalize", f)
		}
	}
}
