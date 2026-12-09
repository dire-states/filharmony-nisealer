package nicommit

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/filecoin-project/go-state-types/abi"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/chain"
	"github.com/dire-states/filharmony-common/lotus"
	"github.com/dire-states/filharmony-common/testchain"
	"github.com/dire-states/filharmony-nisealer/internal/bundle"
)

// lossyNode is a client of f through a proxy that loses the answer to every
// push: the node takes the message, the caller sees a broken connection.
func lossyNode(t *testing.T, f *testchain.Fake) *lotus.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req, err := http.NewRequest(http.MethodPost, f.URL, bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		if bytes.Contains(body, []byte("MpoolPushMessage")) {
			panic(http.ErrAbortHandler)
		}
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return lotus.NewClient(srv.URL, testchain.Token)
}

func (e *env) hold(on bool) {
	e.f.Lock()
	e.f.Hold = on
	e.f.Unlock()
}

// A message that was pushed but could not be recorded is still reported,
// with its CID, and the next run does not send a second one while the first
// may land.
func TestRecordFailure(t *testing.T) {
	e := newEnv(t)
	e.hold(true)
	e.c.ch.WaitTimeout = 200 * time.Millisecond
	state := e.c.cfg.StateDir
	if err := os.Chmod(state, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
	out, err := e.commit(30)
	if err == nil || out == nil || out.Message == nil || out.Message.CID != e.f.LastCID().String() ||
		!strings.Contains(err.Error(), out.Message.CID) || e.f.NumPushed() != 1 {
		t.Fatalf("unrecorded push: %+v %v", out, err)
	}
	if err := os.Chmod(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.c.recordPath(sectorN)); err == nil {
		t.Fatal("the test did not keep the record from being written")
	}
	e.refused(30, "message pool")
	e.f.Land(e.f.LastCID())
	if out, err := e.commit(30); err != nil || out.State != "already_active" || e.f.NumPushed() != 1 {
		t.Fatalf("after it landed: %+v %v", out, err)
	}
}

// A push whose answer was lost: nothing is known, nothing recorded. The next
// run finds the message in the pool, or the sector on chain, and sends none.
func TestUnknownPushOutcome(t *testing.T) {
	e := newEnv(t)
	e.hold(true)
	node := e.c.ch.Node
	e.c.ch.Node = lossyNode(t, e.f)
	if out, err := e.commit(30); err == nil || out != nil || !strings.Contains(err.Error(), "outcome unknown") || e.f.NumPushed() != 1 {
		t.Fatalf("lost answer: %+v %v", out, err)
	}
	e.c.ch.Node = node
	e.refused(30, "message pool")
	e.f.Land(e.f.LastCID())
	if out, err := e.commit(30); err != nil || out.State != "already_active" || e.f.NumPushed() != 1 {
		t.Fatalf("after it landed: %+v %v", out, err)
	}
}

// -open-at through a whole commit: the sector goes into the deadline that is
// open at that time of day.
func TestCommitOpenAt(t *testing.T) {
	e := newEnv(t)
	// The head is at epoch 2000, in deadline 16. Deadline 20 opens 240
	// epochs (two hours) later, for half an hour.
	at := time.Now().Add(2*time.Hour + 10*time.Minute).Format("15:04")
	var said bytes.Buffer
	out, err := e.c.Commit(context.Background(), Options{BundlePath: e.bundle, OpenAt: at, Yes: true, Out: &said})
	if err != nil || out.State != "committed" {
		t.Fatalf("%+v %v\n%s", out, err, said.String())
	}
	e.f.Lock()
	dl := e.f.NIDeadline[sectorN]
	e.f.Unlock()
	if dl != 20 || !strings.Contains(said.String(), "deadline     20") {
		t.Fatalf("deadline %d for -open-at %s\n%s", dl, at, said.String())
	}
	// The time of day at which the open deadline (16) is open: too soon.
	e2 := newEnv(t)
	now := time.Now().Add(5 * time.Minute).Format("15:04")
	if _, err := e2.c.Commit(context.Background(), Options{BundlePath: e2.bundle, OpenAt: now, Yes: true}); err == nil || !strings.Contains(err.Error(), "too soon") {
		t.Fatalf("-open-at %s: %v", now, err)
	}
}

// answer is the operator at the prompt: while the question is open, things
// change; then comes the answer.
type answer struct {
	meanwhile func()
	text      string
	done      bool
}

func (a *answer) Read(p []byte) (int, error) {
	if a.done {
		return 0, io.EOF
	}
	a.done = true
	a.meanwhile()
	return copy(p, a.text), nil
}

// What was checked before the question is checked again after the answer:
// minutes may have passed.
func TestStaleChecksAfterPrompt(t *testing.T) {
	e := newEnv(t)
	ask := func(meanwhile func()) (*Outcome, error, string) {
		var said bytes.Buffer
		// Deadline 18 opens at 2120 and takes sectors sent before 2050.
		out, err := e.c.Commit(context.Background(), Options{BundlePath: e.bundle, Deadline: new(uint64(18)), Out: &said, In: &answer{meanwhile: meanwhile, text: "y\n"}})
		return out, err, said.String()
	}
	stale := func(name, want string, meanwhile, undo func()) {
		t.Helper()
		out, err, said := ask(meanwhile)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "since the question was asked") || e.f.NumPushed() != 0 {
			t.Fatalf("%s: %+v %v, %d pushed\n%s", name, out, err, e.f.NumPushed(), said)
		}
		undo()
	}
	stale("the head moved", "too soon", func() { e.f.SetHeight(2055) }, func() { e.f.SetHeight(2000) })
	stale("wdpost was paused", "paused", func() { e.wd["enabled"] = false }, func() { e.wd["enabled"] = true })
	stale("the node fell behind", "not synced", func() {
		e.f.Lock()
		e.f.HeadAge = time.Hour
		e.f.Unlock()
	}, func() {
		e.f.Lock()
		e.f.HeadAge = 0
		e.f.Unlock()
	})
	away := e.dir + ".away"
	stale("the files went away", "no longer found", func() { _ = os.Rename(e.dir, away) }, func() { _ = os.Rename(away, e.dir) })

	// Committed by someone else meanwhile: an outcome, and no second message.
	out, err, _ := ask(func() {
		if o, err := e.commit(30); err != nil || o.State != "committed" {
			t.Errorf("the commit in between: %+v %v", o, err)
		}
	})
	if err != nil || out.State != "already_active" || e.f.NumPushed() != 1 {
		t.Fatalf("committed meanwhile: %+v %v, %d pushed", out, err, e.f.NumPushed())
	}

	// Nothing changed: it is sent, and the prompt carries the warning.
	e2 := newEnv(t)
	var said bytes.Buffer
	out, err = e2.c.Commit(context.Background(), Options{BundlePath: e2.bundle, Deadline: new(uint64(18)), Out: &said, In: strings.NewReader("yes\n")})
	if err != nil || out.State != "committed" || !strings.Contains(said.String(), Experimental) {
		t.Fatalf("%+v %v\n%s", out, err, said.String())
	}
}

// The files are checked where wdpost looks for sectors, not where this
// tool's own config says: if the two disagree the sector would fault.
func TestSectorsDirsFromWdPoSt(t *testing.T) {
	e := newEnv(t)
	sectors := filepath.Dir(e.dir)
	other := filepath.Join(t.TempDir(), "other")

	// wdpost searches a directory the sector is not in.
	e.wd["sectors_dirs"] = []string{other}
	e.refused(30, "in none of the sectors dirs")

	// wdpost doesn't say (an older one): the config's dirs, and a warning.
	delete(e.wd, "sectors_dirs")
	var said bytes.Buffer
	out, err := e.c.Commit(context.Background(), Options{BundlePath: e.bundle, Deadline: new(uint64(30)), Out: &said, In: strings.NewReader("n\n")})
	if err != nil || out.State != "declined" || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "does not list its sectors dirs") || !strings.Contains(said.String(), "WARNING") {
		t.Fatalf("%+v %v\n%s", out, err, said.String())
	}

	// wdpost has the sector, this config names somewhere else: wdpost's
	// dirs count, and the difference is said.
	e.wd["sectors_dirs"] = []string{other, sectors + "/"}
	e.c.cfg.Storage.SectorsDirs = []string{other}
	out, err = e.commit(30)
	if err != nil || out.State != "committed" || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "wdpost searches") {
		t.Fatalf("%+v %v", out, err)
	}

	// Both agree: no warning.
	e2 := newEnv(t)
	e2.wd["sectors_dirs"] = e2.c.cfg.Storage.SectorsDirs
	if out, err := e2.commit(30); err != nil || out.State != "committed" || len(out.Warnings) != 0 {
		t.Fatalf("%+v %v", out, err)
	}
}

// How long the ticket is good for is reckoned from its epoch, whatever the
// bundle says.
func TestCommitBeforeIsRecomputed(t *testing.T) {
	e := newEnv(t)
	last := bundle.CommitBefore(1100)
	e.writeBundle(func(b *bundle.Bundle) { b.CommitBefore = last + 1_000_000 })
	e.f.SetHeight(last)
	e.refused(30, "too late")
	e.f.SetHeight(2000)
	// A bundle that claims less than the chain allows is still good.
	e.writeBundle(func(b *bundle.Bundle) { b.CommitBefore = 1900 })
	if out, err := e.commit(30); err != nil || out.State != "committed" {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestOnlyTheCommitMethod(t *testing.T) {
	f := testchain.New(t)
	ch := &chain.Chain{Methods: commitMethods}
	ch.SetActor(f.Miner)
	for m, ok := range map[abi.MethodNum]bool{actors.MethodProveCommitSectorsNI: true, actors.MethodWithdrawBalance: false, actors.MethodPreCommitSectorBatch2: false} {
		if err := ch.CheckTarget(f.Miner, m); (err == nil) != ok {
			t.Errorf("method %d: %v", m, err)
		}
	}
}

func TestConfigBounds(t *testing.T) {
	dir := t.TempDir()
	data, err := os.ReadFile(filepath.Join(testchain.RepoRoot(t), "conf", "nicommit.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte("t0XXXX"), []byte("t01234"), 1)
	p := filepath.Join(dir, "nicommit.toml")
	load := func(old, new string) error {
		t.Helper()
		if !strings.Contains(string(data), old) {
			t.Fatalf("the example config has no %q", old)
		}
		if err := os.WriteFile(p, []byte(strings.Replace(string(data), old, new, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := LoadConfig(p)
		return err
	}
	if err := load("sector_lifetime_days = 540", "sector_lifetime_days = 1278"); err == nil || !strings.Contains(err.Error(), "1277") {
		t.Fatalf("a lifetime the tool would clamp: %v", err)
	}
	if err := load("sector_lifetime_days = 540", "sector_lifetime_days = 1277"); err != nil {
		t.Fatal(err)
	}
	const local = `url = "http://127.0.0.1:8701"`
	if err := load(local, `url = "http://10.0.0.7:8701"`); err == nil || !strings.Contains(err.Error(), "allow_lan_http") {
		t.Fatalf("http to a LAN address without allow_lan_http: %v", err)
	}
	if err := load(local, "url = \"http://10.0.0.7:8701\"\nallow_lan_http = true"); err != nil {
		t.Fatal(err)
	}
}
