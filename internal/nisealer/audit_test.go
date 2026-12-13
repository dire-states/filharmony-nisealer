package nisealer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/filecoin-project/go-state-types/abi"

	"github.com/dire-states/filharmony-common/actors"
	"github.com/dire-states/filharmony-common/runner"
	"github.com/dire-states/filharmony-common/store"
	"github.com/dire-states/filharmony-common/testchain"
)

// sleeper is a stand-in task that records its pid and then hangs.
const sleeper = "#!/bin/sh\ncat >/dev/null; echo $$ > \"$0.pid\"; sleep 300\n"

// hang replaces task in bin by the sleeper and returns a func that puts the
// working stand-in back.
func hang(t *testing.T, bin, task string) (restore func()) {
	t.Helper()
	p := filepath.Join(bin, task)
	orig, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(sleeper), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.WriteFile(p, orig, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func taskPid(t *testing.T, bin, task string) int {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(filepath.Join(bin, task+".pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not start", task)
	return 0
}

func gone(pid int) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func jobCount(t *testing.T, s *service) int {
	t.Helper()
	jobs, err := s.jobs.List(0)
	if err != nil {
		t.Fatal(err)
	}
	return len(jobs)
}

// A daemon that died with a job running finds, at its next start, the job
// interrupted and the sector unlocked and resumable.
func TestRestartWithInterruptedJob(t *testing.T) {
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
	// As the dead daemon left it: a job recorded as running, named by the
	// sector, and no error.
	const id = "20261207-101010-deadbeef"
	n := uint64(100)
	if err := store.WriteJSON(filepath.Join(s.path("jobs"), id+".json"), &runner.Job{ID: id, Task: "fm-pc2", Sector: &n, State: runner.Running, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	sec := s.sectors[100]
	if err := s.update(sec, func() { sec.Job, sec.LastError = id, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sectorResume(100); err == nil {
		t.Fatal("resumed while a job is on the sector")
	}
	s.close()
	_ = os.Remove(fail)

	s1, err := newService(s.cfg, s.ch)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.close()
	if j, err := s1.jobs.Get(id); err != nil || j.State != runner.Interrupted {
		t.Fatalf("job after restart: %+v %v", j, err)
	}
	st, err := s1.sectorStatus(context.Background(), 100)
	if err != nil || st.Job != "" || st.State != stPC1Done || st.LastError == nil || st.LastError.Step != "pc2" ||
		!strings.Contains(st.LastError.Message, "interrupted by a daemon restart") || !strings.HasPrefix(st.Next, "ni_sector_resume") {
		t.Fatalf("sector after restart: %+v %v", st, err)
	}
	if _, err := s1.sectorResume(100); err != nil {
		t.Fatal(err)
	}
	mustReady(t, s1, 100)
}

// A cancelled job stops the pipeline: the sector stays where it was and goes
// on only when resumed.
func TestCancel(t *testing.T) {
	bin := fakeTasks(t)
	restore := hang(t, bin, "fm-pc1")
	s := newTestService(t, testchain.New(t), testOpts{bin: bin})
	ctx := context.Background()
	srv := s.server("tok")
	if _, err := s.sectorCreate(ctx, createInput{}); err != nil {
		t.Fatal(err)
	}
	pid := taskPid(t, bin, "fm-pc1")
	st, err := s.sectorStatus(context.Background(), 100)
	if err != nil || st.Job == "" || st.State != stPacked {
		t.Fatalf("while pc1 runs: %+v %v", st, err)
	}
	// Nothing else touches the sector while its job runs.
	if _, err := s.sectorResume(100); err == nil {
		t.Fatal("resumed next to a running job")
	}
	if _, err := s.sectorRemove(100); err == nil {
		t.Fatal("removed next to a running job")
	}
	arg, _ := json.Marshal(jobInput{ID: st.Job})
	if _, err := srv.Call(ctx, "ni_job_cancel", arg); err != nil {
		t.Fatal(err)
	}
	sec := settle(t, s, 100, 20*time.Second)
	if sec.State != stPacked || sec.LastError == nil || sec.LastError.Step != "pc1" || !gone(pid) {
		t.Fatalf("after cancel: %s %+v", sec.State, sec.LastError)
	}
	if j, err := s.jobs.Get(st.Job); err != nil || j.State != runner.Canceled {
		t.Fatalf("job: %+v %v", j, err)
	}
	if _, err := srv.Call(ctx, "ni_job_cancel", arg); err == nil {
		t.Fatal("a finished job was cancelled")
	}
	// It does not go on by itself.
	time.Sleep(200 * time.Millisecond)
	if n := jobCount(t, s); n != 2 {
		t.Fatalf("%d jobs after the cancel, want 2 (ap, pc1)", n)
	}
	// Started again, pc1 no longer shows the canceled run's error; canceled
	// again, it does.
	if _, err := s.sectorResume(100); err != nil {
		t.Fatal(err)
	}
	st, err = s.sectorStatus(ctx, 100)
	if err != nil || st.Job == "" || st.LastError != nil {
		t.Fatalf("pc1 started again: %+v %v", st, err)
	}
	taskPid(t, bin, "fm-pc1")
	arg, _ = json.Marshal(jobInput{ID: st.Job})
	if _, err := srv.Call(ctx, "ni_job_cancel", arg); err != nil {
		t.Fatal(err)
	}
	if sec := settle(t, s, 100, 20*time.Second); sec.LastError == nil || sec.LastError.Step != "pc1" {
		t.Fatalf("after the second cancel: %+v", sec.LastError)
	}
	restore()
	if _, err := s.sectorResume(100); err != nil {
		t.Fatal(err)
	}
	mustReady(t, s, 100)
}

// Stopping the daemon stops its jobs: a task is its own process group and
// would otherwise go on sealing with nobody to record its end.
func TestShutdownStopsJobs(t *testing.T) {
	bin := fakeTasks(t)
	restore := hang(t, bin, "fm-pc1")
	f := testchain.New(t)
	s := newTestService(t, f, testOpts{bin: bin})
	if _, err := s.sectorCreate(context.Background(), createInput{}); err != nil {
		t.Fatal(err)
	}
	pid := taskPid(t, bin, "fm-pc1")
	start := time.Now()
	s.shutdown()
	if time.Since(start) > 20*time.Second || !gone(pid) {
		t.Fatalf("shutdown took %s; task gone: %v", time.Since(start), gone(pid))
	}
	st, err := s.sectorStatus(context.Background(), 100)
	if err != nil || st.Job != "" || st.State != stPacked || st.LastError == nil || !strings.Contains(st.LastError.Message, "interrupted") {
		t.Fatalf("after shutdown: %+v %v", st, err)
	}
	if _, err := s.sectorResume(100); err == nil {
		t.Fatal("a job started after the shutdown")
	}
	s.close()
	restore()
	s1, err := newService(s.cfg, s.ch)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.close()
	if _, err := s1.sectorResume(100); err != nil {
		t.Fatal(err)
	}
	mustReady(t, s1, 100)
}

// From the moment a sector exists until it is ready, a job runs for it or
// the next one is about to: no remove gets in between two steps, and the
// pipeline starts nothing on a removed sector.
func TestRemoveWhilePipelineRuns(t *testing.T) {
	s := newTestService(t, testchain.New(t), testOpts{max: 100})
	ctx := context.Background()
	for i := range 10 {
		n := abi.SectorNumber(100 + i)
		done := make(chan *sectorView)
		go func() {
			for {
				if v, err := s.sectorRemove(n); err == nil {
					done <- v
					return
				}
				time.Sleep(50 * time.Microsecond)
			}
		}()
		if _, err := s.sectorCreate(ctx, createInput{}); err != nil {
			t.Fatal(err)
		}
		v := <-done
		finalized := false
		for _, e := range v.Events {
			finalized = finalized || e.Step == "finalize" && strings.Contains(e.Note, "finalized")
		}
		if !finalized || v.LastError != nil {
			t.Fatalf("sector %d was removed in the middle of its pipeline: %+v", n, v.Events)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if got := jobCount(t, s); got != 60 {
		t.Fatalf("%d jobs for 10 sectors, want 6 each", got)
	}
}

// A resume that comes in while a sector is being created must not start a
// second job next to the pipeline's own.
func TestCreateResumeRace(t *testing.T) {
	s := newTestService(t, testchain.New(t), testOpts{max: 100})
	ctx := context.Background()
	for i := range 20 {
		n := abi.SectorNumber(100 + i)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := s.sectorResume(n); err == nil {
					t.Errorf("sector %d: a resume got in next to the pipeline", n)
					return
				}
			}
		}()
		if _, err := s.sectorCreate(ctx, createInput{}); err != nil {
			t.Fatal(err)
		}
		mustReady(t, s, n)
		close(stop)
		wg.Wait()
	}
	if got := jobCount(t, s); got != 120 {
		t.Fatalf("%d jobs for 20 sectors, want 6 each", got)
	}
}

// The free-number search goes past any run of allocated numbers.
func TestNumberSearchPastLongRun(t *testing.T) {
	f := testchain.New(t)
	f.Lock()
	for n := abi.SectorNumber(100); n < 1600; n++ {
		f.Pre[n] = nil
	}
	f.Unlock()
	s := newTestService(t, f, testOpts{lo: 100, hi: 5000})
	v, err := s.sectorCreate(context.Background(), createInput{})
	if err != nil || v.Number != 1600 {
		t.Fatalf("%+v %v", v, err)
	}
	mustReady(t, s, 1600)
}

func TestDestructiveToolsAndNoWrites(t *testing.T) {
	f := testchain.New(t)
	s := newTestService(t, f, testOpts{})
	want := map[string]bool{"ni_sector_remove": true, "ni_job_cancel": true}
	for _, tl := range s.server("tok").Tools() {
		if tl.Destructive != want[tl.Name] {
			t.Errorf("%s: destructive = %v", tl.Name, tl.Destructive)
		}
	}
	// The sealer's chain allows no method at all.
	s.ch.Methods = noMethods
	for _, m := range []abi.MethodNum{actors.MethodProveCommitSectorsNI, actors.MethodPreCommitSectorBatch2, actors.MethodWithdrawBalance} {
		if err := s.ch.CheckTarget(f.Miner, m); err == nil {
			t.Errorf("method %d allowed", m)
		}
	}
}
