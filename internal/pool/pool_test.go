package pool_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/fakta-ai/matchstick/internal/github"
	githubfake "github.com/fakta-ai/matchstick/internal/github/fake"
	"github.com/fakta-ai/matchstick/internal/metrics"
	"github.com/fakta-ai/matchstick/internal/naming"
	"github.com/fakta-ai/matchstick/internal/plan"
	"github.com/fakta-ai/matchstick/internal/pool"
	"github.com/fakta-ai/matchstick/internal/provider"
	providerfake "github.com/fakta-ai/matchstick/internal/provider/fake"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var settings = pool.Settings{
	Instance:    "ci",
	Name:        "build",
	Limits:      plan.Limits{Maximum: 3, RegistrationTimeout: plan.Duration(10 * time.Minute)},
	MaxLifetime: 3 * time.Hour,
	Interval:    30 * time.Second,
	Claim:       pool.Claim{URL: "https://matchstick.example:8443/claim", Certificate: "-----BEGIN CERTIFICATE-----\n"},
}

// world is a pool with its cloud and GitHub in memory.
type world struct {
	t        *testing.T
	settings pool.Settings
	clock    *clock
	machines *providerfake.Provider
	runners  *githubfake.Runners
	metrics  *metrics.Metrics
	pool     *pool.Pool
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldWith(t, settings)
}

func newWorldWith(t *testing.T, s pool.Settings) *world {
	t.Helper()
	c := &clock{t: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
	w := &world{t: t, settings: s, clock: c, machines: providerfake.New(c.now), runners: githubfake.New(c.now)}
	w.restart()
	return w
}

// restart replaces the pool with a new one over the same cloud and GitHub, as a process restart would: everything the
// pool remembered is gone.
func (w *world) restart() {
	w.metrics = metrics.New(prometheus.NewRegistry())
	w.pool = pool.New(w.settings, w.machines, w.runners, w.metrics, slog.New(slog.NewTextHandler(io.Discard, nil)),
		w.clock.now)
}

func (w *world) round() plan.Decision {
	w.t.Helper()
	d, err := w.pool.Round(context.Background())
	if err != nil {
		w.t.Fatalf("round: %v", err)
	}
	return d
}

func (w *world) machineList() []plan.Machine {
	w.t.Helper()
	ms, err := w.machines.List(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return ms
}

func (w *world) runnerList() []plan.Runner {
	w.t.Helper()
	rs, err := w.runners.List(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return rs
}

func (w *world) names() []string {
	var names []string
	for _, m := range w.machineList() {
		names = append(names, m.Name)
	}
	return names
}

// boot brings every pending machine up and registers its runner online and idle, as a working image would.
func (w *world) boot() {
	registered := map[string]bool{}
	for _, r := range w.runnerList() {
		registered[r.Name] = true
	}
	for _, m := range w.machineList() {
		if m.State == plan.Pending {
			w.machines.SetState(m.Name, plan.Running)
			if registered[m.Name] {
				w.runners.SetRunner(m.Name, true, false)
			}
		}
	}
}

func (w *world) counter(c *prometheus.CounterVec, labels ...string) float64 {
	return testutil.ToFloat64(c.WithLabelValues(append([]string{settings.Name}, labels...)...))
}

func (w *world) expectMachines(n int) {
	w.t.Helper()
	if got := len(w.machineList()); got != n {
		w.t.Fatalf("machines = %d (%v), want %d", got, w.names(), n)
	}
}

func (w *world) expectRunners(n int) {
	w.t.Helper()
	if got := len(w.runnerList()); got != n {
		w.t.Fatalf("registrations = %d, want %d", got, n)
	}
}

func TestCreatesAMachineWithARegistrationPerJob(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(2)
	w.round()
	w.expectMachines(2)
	w.expectRunners(2)
	for _, m := range w.machineList() {
		if _, err := naming.Created("ci", "build", m.Name); err != nil {
			t.Errorf("machine name: %v", err)
		}
		// The machine gets its bootstrap only; its configuration stays with the pool until it claims it.
		var b pool.Bootstrap
		raw := w.machines.Bootstrap(m.Name)
		if err := json.Unmarshal(raw, &b); err != nil || b != (pool.Bootstrap{Machine: m.Name,
			ClaimURL: settings.Claim.URL, ClaimCertificate: settings.Claim.Certificate}) {
			t.Errorf("machine %s bootstrap %s (%v)", m.Name, raw, err)
		}
		if strings.Contains(string(raw), "jit:") {
			t.Errorf("machine %s was given its runner configuration: %s", m.Name, raw)
		}
		if want := w.clock.now().Add(settings.MaxLifetime); !m.ExpiresAt.Equal(want) {
			t.Errorf("expires %v, want %v", m.ExpiresAt, want)
		}
	}
	// The next round sees them and creates no more.
	w.round()
	w.expectMachines(2)
}

func TestNeverExceedsTheMaximum(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(10)
	w.round()
	w.expectMachines(3)
	// Stopped machines still count until they are gone; a failing delete keeps them.
	for _, m := range w.machineList() {
		w.machines.SetState(m.Name, plan.Stopped)
	}
	w.machines.Fail("delete", errors.New("boom"), errors.New("boom"), errors.New("boom"))
	w.round()
	w.expectMachines(3)
}

func TestCreatesNothingUntilDemandIsKnown(t *testing.T) {
	w := newWorld(t)
	w.round()
	w.expectMachines(0)
}

func TestJobLifecycle(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	name := w.names()[0]
	w.runners.SetRunner(name, true, true) // took the job
	w.round()
	w.expectMachines(1)

	// The job ends: GitHub removes the ephemeral registration and the image powers the machine off.
	w.runners.Finish(name)
	w.machines.SetState(name, plan.Stopped)
	w.pool.SetDemand(0)
	w.round()
	w.expectMachines(0)
	if got := w.counter(w.metrics.Deletions, "finished"); got != 1 {
		t.Errorf("finished deletions = %v, want 1", got)
	}
}

func TestFinishedMachineLosesItsRegistrationFirst(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	name := w.names()[0]
	w.machines.SetState(name, plan.Stopped) // crashed before GitHub removed the registration
	w.pool.SetDemand(0)
	w.round()
	w.expectMachines(0)
	w.expectRunners(0)
}

func TestFinishedMachineIsDeletedEvenIfGitHubFails(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	w.machines.SetState(w.names()[0], plan.Stopped)
	w.pool.SetDemand(0)
	w.runners.Fail("remove", errors.New("github unavailable"))
	w.round()
	w.expectMachines(0)
}

func TestExpiredMachineIsDeletedMidJob(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	name := w.names()[0]
	w.runners.SetRunner(name, true, true)
	w.clock.advance(settings.MaxLifetime)
	w.round()
	if names := w.names(); len(names) != 1 || names[0] == name {
		t.Fatalf("machines = %v: want the expired one replaced", names)
	}
	if got := w.counter(w.metrics.Deletions, "expired"); got != 1 {
		t.Errorf("expired deletions = %v, want 1", got)
	}
}

func TestUnregisteredMachineIsDeletedAfterTheTimeout(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	name := w.names()[0] // never boots: still pending, its registration offline

	w.clock.advance(9 * time.Minute)
	w.round()
	w.expectMachines(1)

	w.clock.advance(2 * time.Minute)
	w.round()
	if names := w.names(); len(names) != 1 || names[0] == name {
		t.Fatalf("machines = %v: want the unregistered one replaced", names)
	}
	if got := w.counter(w.metrics.Deletions, "unregistered"); got != 1 {
		t.Errorf("unregistered deletions = %v, want 1", got)
	}
}

// longJobs starts n jobs on n machines and runs them past the registration timeout, then ends them: GitHub removes
// each ephemeral registration and the listener reports no more demand. The machines are still running.
func (w *world) longJobs(n int) []string {
	w.t.Helper()
	w.pool.SetDemand(n)
	w.round()
	w.boot()
	names := w.names()
	for _, name := range names {
		w.runners.SetRunner(name, true, true)
	}
	w.round()
	w.clock.advance(40 * time.Minute)
	w.round()
	w.expectMachines(n)
	for _, name := range names {
		w.runners.Finish(name)
	}
	w.pool.SetDemand(0)
	return names
}

func TestALongJobsMachineIsLeftToPowerOffWhenItsJobEnds(t *testing.T) {
	w := newWorld(t)
	name := w.longJobs(1)[0]
	w.round()
	w.expectMachines(1) // its image is sending the job's last logs before it powers off

	w.clock.advance(time.Minute)
	w.machines.SetState(name, plan.Stopped)
	w.round()
	w.expectMachines(0)
	if got := w.counter(w.metrics.Deletions, "finished"); got != 1 {
		t.Errorf("finished deletions = %v, want 1", got)
	}
	if got := w.counter(w.metrics.Deletions, "unregistered"); got != 0 {
		t.Errorf("unregistered deletions = %v, want 0", got)
	}
}

func TestMachinesThatDoNotPowerOffAfterTheirJobsAreDeletedAfterTheTimeout(t *testing.T) {
	w := newWorld(t)
	w.longJobs(3)
	w.round()
	w.clock.advance(9 * time.Minute)
	w.round()
	w.expectMachines(3)

	w.clock.advance(2 * time.Minute)
	w.round()
	w.expectMachines(0)
	if got := w.counter(w.metrics.Deletions, "finished"); got != 3 {
		t.Errorf("finished deletions = %v, want 3", got)
	}
	// They ran their jobs: not machines that never register, so nothing pauses creation.
	if got := testutil.ToFloat64(w.metrics.CreationPaused.WithLabelValues("build")); got != 0 {
		t.Errorf("creation paused = %v, want 0", got)
	}
	w.pool.SetDemand(1)
	w.round()
	w.expectMachines(1)
}

func TestAfterARestartTheTimeoutToPowerOffStartsAgain(t *testing.T) {
	w := newWorld(t)
	w.longJobs(1)
	w.round()
	w.clock.advance(5 * time.Minute)
	w.restart()
	w.pool.SetDemand(0)
	w.round()
	w.clock.advance(9 * time.Minute)
	w.round()
	w.expectMachines(1)
	w.clock.advance(2 * time.Minute)
	w.round()
	w.expectMachines(0)
}

func TestAMachineWhoseJobEndedIsNoSpare(t *testing.T) {
	w := newWorldWith(t, idleSettings())
	w.pool.SetDemand(1)
	w.round() // the job's machine and the spare
	w.boot()
	job := w.startJob()
	w.round()
	w.clock.advance(40 * time.Minute)
	w.round()
	w.runners.Finish(job)
	w.pool.SetDemand(0)
	w.round()

	// The job's machine powers off; the spare, the one runner that can take the next job, stays.
	w.expectMachines(2)
	if got := w.counter(w.metrics.Deletions, "surplus"); got != 0 {
		t.Errorf("surplus deletions = %v, want 0: the spare was deleted", got)
	}
	// The machine powering off is running in the cloud and has no registration: it is no idle runner.
	if got := testutil.ToFloat64(w.metrics.Machines.WithLabelValues("build", "running")); got != 2 {
		t.Errorf("running machines = %v, want 2", got)
	}
	if got := testutil.ToFloat64(w.metrics.Runners.WithLabelValues("build", "idle")); got != 1 {
		t.Errorf("idle runners = %v, want 1", got)
	}
	if got := w.gauge(w.metrics.Spares); got != 1 {
		t.Errorf("spares = %v, want 1", got)
	}

	w.clock.advance(30 * time.Second)
	w.machines.SetState(job, plan.Stopped)
	w.round()
	if names := w.names(); len(names) != 1 || names[0] == job {
		t.Fatalf("machines = %v: want the spare alone", names)
	}
	w.startJob() // the next job starts on the spare at once
}

func TestAQueuedJobGetsAMachineWhileTheLastOnePowersOff(t *testing.T) {
	w := newWorld(t)
	ended := w.longJobs(1)[0]
	w.pool.SetDemand(1) // the next job was queued as the last one ended
	w.round()
	w.expectMachines(2)
	w.boot()
	w.startJob()
	if got := w.counter(w.metrics.Deletions, "unregistered"); got != 0 {
		t.Errorf("unregistered deletions = %v, want 0", got)
	}
	w.machines.SetState(ended, plan.Stopped)
	w.round()
	w.expectMachines(1)
}

func TestAMachineWhoseJobEndedCountsTowardTheMaximum(t *testing.T) {
	s := settings
	s.Limits.Maximum = 1
	w := newWorldWith(t, s)
	ended := w.longJobs(1)[0]
	w.pool.SetDemand(1)
	w.round()
	w.expectMachines(1) // the next job waits until the machine powering off is gone
	w.machines.SetState(ended, plan.Stopped)
	w.round() // deletes it
	w.round() // creates the next
	if names := w.names(); len(names) != 1 || names[0] == ended {
		t.Fatalf("machines = %v: want one new machine", names)
	}
}

func TestMachineWhoseRunnerNeverConnectsIsDeletedWithItsRegistration(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	name := w.names()[0]
	w.machines.SetState(name, plan.Running) // boots, but the runner never comes online
	w.clock.advance(11 * time.Minute)
	w.round()
	for _, r := range w.runnerList() {
		if r.Name == name {
			t.Errorf("registration of %s kept", name)
		}
	}
	if names := w.names(); len(names) != 1 || names[0] == name {
		t.Fatalf("machines = %v: want %s replaced", names, name)
	}
}

func TestMachinesThatNeverRegisterPauseCreation(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(3)
	w.round()
	for _, m := range w.machineList() {
		w.machines.SetState(m.Name, plan.Running) // boots, but its runner never comes online
	}
	w.clock.advance(11 * time.Minute)
	w.round()
	w.expectMachines(0)
	if got := testutil.ToFloat64(w.metrics.CreationPaused.WithLabelValues("build")); got != 1 {
		t.Errorf("creation paused = %v, want 1", got)
	}
	w.clock.advance(5 * time.Minute)
	w.round()
	w.expectMachines(0)
	w.clock.advance(6 * time.Minute)
	w.round()
	w.expectMachines(3)
}

// Runners that GitHub's list never showed online ran a short job after all: each job's completion arrives while GitHub
// removes the registration. The machines are left to power off, and are no machines that never registered: creation
// is not paused.
func TestAJobCompletedDuringAnUnregisteredRemovalIsNoRegistrationFailure(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(3)
	w.round()
	for _, m := range w.machineList() {
		w.machines.SetState(m.Name, plan.Running)
	}
	w.runners.AfterRemove(func(name string, err error) {
		if err == nil {
			w.pool.JobCompleted(name)
		}
	})
	w.pool.SetDemand(0)
	w.clock.advance(11 * time.Minute)
	w.round()
	w.expectMachines(3)
	w.expectRunners(0)
	if got := w.gauge(w.metrics.CreationPaused); got != 0 {
		t.Errorf("creation paused = %v, want 0", got)
	}
	w.runners.AfterRemove(nil)
	for _, m := range w.machineList() {
		w.machines.SetState(m.Name, plan.Stopped) // they power off
	}
	w.pool.SetDemand(1)
	w.round() // deletes them
	w.round() // and, unpaused, creates for the next job
	w.expectMachines(1)
}

func TestSuccessiveMachinesThatNeverConnectPauseCreation(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	for range 3 {
		w.round() // creates one machine, its JIT registration stays offline
		for _, m := range w.machineList() {
			w.machines.SetState(m.Name, plan.Running)
		}
		w.clock.advance(11 * time.Minute)
	}
	w.round() // the third is deleted: creation pauses
	if got := testutil.ToFloat64(w.metrics.CreationPaused.WithLabelValues("build")); got != 1 {
		t.Fatalf("creation paused = %v, want 1", got)
	}
	w.expectMachines(0)
}

// Machines whose runners never came online count toward the pause once GitHub has removed their registrations, even if
// the cloud then fails to delete them: the next rounds see them running without registrations and delete them as
// finished.
func TestMachinesThatNeverRegisterPauseCreationEvenIfTheCloudFailsToDeleteThem(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(3)
	w.round()
	for _, m := range w.machineList() {
		w.machines.SetState(m.Name, plan.Running) // boots, but its runner never comes online
	}
	w.clock.advance(11 * time.Minute)
	failure := errors.New("cloud unavailable")
	w.machines.Fail("delete", failure, failure, failure)
	w.round()
	w.expectMachines(3)
	w.expectRunners(0)
	if got := w.gauge(w.metrics.CreationPaused); got != 1 {
		t.Fatalf("creation paused = %v, want 1", got)
	}

	w.round()
	w.clock.advance(11 * time.Minute)
	w.round()
	w.expectMachines(0)
	if got := w.counter(w.metrics.Deletions, "finished"); got != 3 {
		t.Errorf("finished deletions = %v, want 3", got)
	}
}

// GitHub's runner list can show a runner offline and idle while it runs a job, for many minutes, and refuse to remove
// its registration all the while. A machine whose runner the pool saw busy is kept through that, also by a pool that
// restarts meanwhile and never saw it online, and is deleted as finished once its job ends.
func TestAMachineWhoseBusyRunnerIsListedOfflineIsKeptUntilItsJobEnds(t *testing.T) {
	s := settings
	s.Limits.Maximum = 1 // no replacement is made while GitHub refuses
	w := newWorldWith(t, s)
	name := w.created(1)[0]
	w.expectClaim(name, w.machines.Proof(name)) // its configuration is released
	w.boot()
	w.startJob()
	w.round() // the pool sees it busy
	w.clock.advance(3 * time.Minute)
	w.runners.Misreport(name, false, false)
	asked := 0
	for range 50 { // 25 minutes: the job runs on, well past the registration timeout
		w.clock.advance(30 * time.Second)
		asked += len(w.round().Deletions)
		w.expectMachines(1)
	}
	if got := w.counter(w.metrics.Deletions, "unregistered") + w.counter(w.metrics.Deletions, "offline"); got != 0 {
		t.Errorf("unregistered and offline deletions = %v, want 0", got)
	}
	w.restart()
	w.pool.SetDemand(1)
	for range 4 {
		w.clock.advance(30 * time.Second)
		asked += len(w.round().Deletions)
		w.expectMachines(1)
	}
	w.expectRunners(1)
	// The process that saw it busy knows its runner took a job, which is never offline or unregistered: it never asks.
	// The new process, which had not seen it, asks once; GitHub's refusal tells it the runner took a job.
	if asked != 1 {
		t.Errorf("removals asked = %d, want 1", asked)
	}
	if got := w.gauge(w.metrics.CreationPaused); got != 0 {
		t.Errorf("creation paused = %v, want 0", got)
	}

	w.finishJob(name)
	w.pool.SetDemand(0)
	w.round()
	w.expectMachines(0)
	if got := w.counter(w.metrics.Deletions, "finished"); got != 1 {
		t.Errorf("finished deletions = %v, want 1", got)
	}
	if got := w.counter(w.metrics.Deletions, "unregistered") + w.counter(w.metrics.Deletions, "offline"); got != 0 {
		t.Errorf("unregistered and offline deletions = %v, want 0", got)
	}
}

// A machine is created and claims its configuration, and its runner takes a job, but GitHub's runner list never shows
// the runner online. At the registration timeout GitHub refuses to remove the registration: the runner is running a
// job. The machines are kept until their jobs end, and are no machines that never registered: creation is not paused.
func TestAMachineWhoseRunnerWasNeverListedOnlineIsKeptWhileGitHubSaysItRunsAJob(t *testing.T) {
	w := newWorld(t)
	names := w.created(3)
	for _, name := range names {
		w.expectClaim(name, w.machines.Proof(name))
		w.machines.SetState(name, plan.Running)
		w.runners.SetRunner(name, true, true)   // takes a job...
		w.runners.Misreport(name, false, false) // ...which the runner list never shows
	}
	for range 30 { // 15 minutes, past the registration timeout
		w.clock.advance(30 * time.Second)
		w.round()
		w.expectMachines(3)
	}
	w.expectRunners(3)
	if got := w.counter(w.metrics.Deletions, "unregistered"); got != 0 {
		t.Errorf("unregistered deletions = %v, want 0", got)
	}
	if got := w.gauge(w.metrics.CreationPaused); got != 0 {
		t.Errorf("creation paused = %v, want 0", got)
	}

	for _, name := range names {
		w.finishJob(name)
	}
	w.pool.SetDemand(0)
	w.round()
	w.expectMachines(0)
	if got := w.counter(w.metrics.Deletions, "finished"); got != 3 {
		t.Errorf("finished deletions = %v, want 3", got)
	}
}

func TestAMachineThatNeverRegisteredWaitsForItsRegistrationsRemoval(t *testing.T) {
	w := newWorld(t)
	name := w.created(1)[0]
	w.machines.SetState(name, plan.Running) // boots, but its runner never comes online
	w.clock.advance(11 * time.Minute)
	w.runners.Fail("remove", errors.New("github unavailable"))
	w.round()
	if !slices.Contains(w.names(), name) {
		t.Fatalf("machines = %v: %s deleted before its registration was removed", w.names(), name)
	}
	w.round()
	if slices.Contains(w.names(), name) {
		t.Fatalf("machines = %v: want %s deleted", w.names(), name)
	}
	if got := w.counter(w.metrics.Deletions, "unregistered"); got != 1 {
		t.Errorf("unregistered deletions = %v, want 1", got)
	}
}

// A runner that came online and is then offline and idle, its registration in place, can take no job: its machine is
// deleted as offline a registration timeout after the pool last saw it online, and replaced. It did register, so
// creation is not paused.
func TestMachinesWhoseRunnersWentOfflineAreDeletedAfterTheTimeout(t *testing.T) {
	w := newWorld(t)
	names := w.created(3)
	w.boot()
	w.round() // the pool sees them online
	for _, name := range names {
		w.runners.SetRunner(name, false, false)
	}
	w.clock.advance(9 * time.Minute)
	w.round()
	w.expectMachines(3)

	w.clock.advance(2 * time.Minute)
	w.round()
	for _, name := range names {
		if slices.Contains(w.names(), name) {
			t.Errorf("machines = %v: want %s deleted", w.names(), name)
		}
	}
	w.round() // replaces them
	w.expectMachines(3)
	w.expectRunners(3) // theirs were removed, the replacements registered
	if got := w.counter(w.metrics.Deletions, "offline"); got != 3 {
		t.Errorf("offline deletions = %v, want 3", got)
	}
	if got := w.counter(w.metrics.Deletions, "unregistered"); got != 0 {
		t.Errorf("unregistered deletions = %v, want 0", got)
	}
	if got := w.gauge(w.metrics.CreationPaused); got != 0 {
		t.Errorf("creation paused = %v, want 0", got)
	}
}

func TestDrainBeforeDemandIsKnown(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	w.restart()
	w.pool.SetDraining(true)
	w.round()
	w.expectMachines(0)
}

// drainOnCreate is a provider that starts a drain when its first machine is created, as an operator's drain request
// arriving mid-round would.
type drainOnCreate struct {
	*providerfake.Provider
	pool *pool.Pool
	once sync.Once
}

func (d *drainOnCreate) Create(ctx context.Context, spec provider.CreateSpec) error {
	d.once.Do(func() { d.pool.SetDraining(true) })
	return d.Provider.Create(ctx, spec)
}

func TestDrainStopsTheRoundsRemainingCreations(t *testing.T) {
	w := newWorld(t)
	machines := &drainOnCreate{Provider: w.machines}
	big := settings
	big.Limits.Maximum = 20
	p := pool.New(big, machines, w.runners, w.metrics, slog.New(slog.NewTextHandler(io.Discard, nil)), w.clock.now)
	machines.pool = p
	p.SetDemand(20)
	if _, err := p.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(w.machineList()); n > 4 {
		t.Errorf("%d machines created after the drain began; want at most the 4 already started", n)
	}
}

func TestOrphanRegistrationIsRemoved(t *testing.T) {
	w := newWorld(t)
	// A crash between the registration and the machine leaves a registration with no machine.
	name := naming.New("ci", "build", w.clock.now())
	if _, err := w.runners.JITConfig(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	w.round()
	w.expectRunners(1)
	w.clock.advance(11 * time.Minute)
	w.round()
	w.expectRunners(0)
	if got := w.counter(w.metrics.Removals, "orphan"); got != 1 {
		t.Errorf("orphan removals = %v, want 1", got)
	}
}

func TestFailedCreationRemovesItsRegistration(t *testing.T) {
	w := newWorld(t)
	w.machines.Fail("create", errors.New("invalid image"))
	w.pool.SetDemand(1)
	w.round()
	w.expectMachines(0)
	w.expectRunners(0)
	if got := w.counter(w.metrics.CreationFailures, "cloud"); got != 1 {
		t.Errorf("cloud failures = %v, want 1", got)
	}
	// The next round tries again.
	w.round()
	w.expectMachines(1)
}

func TestFailedCreationAndFailedRemovalLeavesAnOrphanForLater(t *testing.T) {
	w := newWorld(t)
	w.machines.Fail("create", errors.New("invalid image"))
	w.runners.Fail("remove", errors.New("github unavailable"))
	w.pool.SetDemand(0)
	w.pool.SetDemand(1)
	w.round()
	w.expectMachines(0)
	w.expectRunners(1)
	w.pool.SetDemand(0)
	w.clock.advance(11 * time.Minute)
	w.round()
	w.expectRunners(0)
}

func TestCapacityErrorsBackOff(t *testing.T) {
	w := newWorld(t)
	w.machines.Fail("create", fmt.Errorf("quota: %w", provider.ErrCapacity))
	w.pool.SetDemand(1)
	w.round()
	w.expectMachines(0)
	w.expectRunners(0)
	w.round()
	w.expectMachines(0) // paused
	w.clock.advance(2 * time.Minute)
	w.round()
	w.expectMachines(1)
}

func TestScaleDownRemovesAnIdleRegistrationBeforeItsMachine(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(2)
	w.round()
	w.boot()
	w.pool.SetDemand(0)
	w.round()
	w.expectMachines(0)
	w.expectRunners(0)
	if got := w.counter(w.metrics.Deletions, "surplus"); got != 2 {
		t.Errorf("surplus deletions = %v, want 2", got)
	}
}

func TestScaleDownKeepsAMachineWhoseRunnerJustTookAJob(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	w.pool.SetDemand(0)
	// Between gather and act the runner takes a job: GitHub refuses the removal.
	w.runners.Fail("remove", github.ErrJobRunning)
	w.round()
	w.expectMachines(1)
	w.expectRunners(1)
}

func TestScaleDownKeepsTheMachineIfTheRegistrationCannotBeRemoved(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	w.pool.SetDemand(0)
	w.runners.Fail("remove", errors.New("github unavailable"))
	w.round()
	w.expectMachines(1)
	w.round()
	w.expectMachines(0)
}

// GitHub can list a just-in-time runner online and idle for a moment after its job completes, before it removes the
// registration, and the demand that falls with the job starts a round at once. The pool knows the runner took a job,
// from the runner list or from the listener's messages, so its machine is never surplus; a runner that never took a
// job is still reclaimed.
func TestARunnerWhoseJobJustCompletedIsNoSurplusWhileGitHubStillListsItIdle(t *testing.T) {
	for _, learned := range []string{"runner list", "messages"} {
		t.Run(learned, func(t *testing.T) {
			w := newWorld(t)
			w.pool.SetDemand(2)
			w.round()
			w.boot()
			names := w.names()
			used, unused := names[0], names[1]
			if learned == "runner list" {
				w.runners.SetRunner(used, true, true)
				w.round() // the pool sees it busy
			} else {
				w.pool.JobTaken(used) // the job started, and completed before a round listed it busy
				w.pool.JobCompleted(used)
			}
			w.runners.SetRunner(used, true, false) // completed, still listed
			w.pool.SetDemand(0)                    // the other job was cancelled before it started
			w.round()
			if names := w.names(); !slices.Equal(names, []string{used}) {
				t.Fatalf("machines = %v, want %s alone: its job's machine powers off, %s, which ran nothing, goes",
					names, used, unused)
			}
			w.clock.advance(30 * time.Second)
			w.round() // a periodic round while GitHub still lists it
			w.expectMachines(1)
			w.expectRunners(1)

			w.finishJob(used)
			w.round()
			w.expectMachines(0)
			if got := w.counter(w.metrics.Deletions, "finished"); got != 1 {
				t.Errorf("finished deletions = %v, want 1", got)
			}
			if got := w.counter(w.metrics.Deletions, "surplus"); got != 1 {
				t.Errorf("surplus deletions = %v, want 1", got)
			}
		})
	}
}

// removals counts the registration removals the pool asks GitHub for.
func (w *world) removals() *int {
	var mu sync.Mutex
	n := new(int)
	w.runners.BeforeRemove(func(string) {
		mu.Lock()
		*n++
		mu.Unlock()
	})
	return n
}

// A long job that GitHub lists online and idle while it runs, then completes with its registration still listed: the
// machine is left alone while the job runs, however long, and gets the registration timeout from the completion to
// power off before it is deleted as finished.
func TestAMachineGetsTheRegistrationTimeoutFromItsJobsCompletionToPowerOff(t *testing.T) {
	w := newWorld(t)
	asked := w.removals()
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	name := w.names()[0]
	w.pool.JobTaken(name)
	w.runners.SetRunner(name, true, true)
	w.runners.Misreport(name, true, false) // listed idle while it runs
	for range 80 {                         // 40 minutes
		w.clock.advance(30 * time.Second)
		w.round()
	}
	w.expectMachines(1)

	w.runners.SetRunner(name, true, false) // completed; GitHub still lists it
	w.pool.JobCompleted(name)
	w.pool.SetDemand(0)
	for range 20 { // the image's post-job work: within the registration timeout
		w.round()
		w.clock.advance(30 * time.Second)
	}
	w.expectMachines(1)
	if *asked != 0 {
		t.Fatalf("removals asked = %d before the registration timeout from the completion, want 0", *asked)
	}
	w.clock.advance(30 * time.Second)
	w.round()
	w.expectMachines(0)
	w.expectRunners(0)
	if got := w.counter(w.metrics.Deletions, "finished"); got != 1 {
		t.Errorf("finished deletions = %v, want 1", got)
	}
}

// A refusal after a completion (GitHub says the runner runs a job) moves the job's end to the refusal: GitHub is
// asked again a registration timeout later, not before, and the completion stays.
func TestARefusalAfterACompletionMovesTheJobsEnd(t *testing.T) {
	w := newWorld(t)
	asked := w.removals()
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	name := w.startJob()
	w.pool.JobCompleted(name) // a completion the runner's state contradicts
	w.pool.SetDemand(0)
	w.round()
	w.clock.advance(11 * time.Minute)
	w.round() // GitHub refuses
	for range 19 {
		w.clock.advance(30 * time.Second)
		w.round()
	}
	w.expectMachines(1)
	if *asked != 1 {
		t.Errorf("removals asked = %d within the registration timeout of the refusal, want 1", *asked)
	}
	w.clock.advance(time.Minute)
	w.round()
	if *asked != 2 {
		t.Errorf("removals asked = %d after the registration timeout of the refusal, want 2", *asked)
	}
	w.finishJob(name)
	w.round()
	w.expectMachines(0)
}

// GitHub refuses to remove a registration because the runner runs a job; the job completes, and its completion
// reaches the pool before the refusal does. The completion stands: the machine serves nothing, so the pool's one idle
// spare is no surplus.
func TestACompletionThatOvertakesARefusalStands(t *testing.T) {
	s := idleSettings()
	s.Limits.Maximum = 2 // no replacement is made while GitHub refuses
	w := newWorldWith(t, s)
	w.pool.SetDemand(1)
	w.round() // the job's machine and the spare
	w.boot()
	w.round() // the pool sees both online
	names := w.names()
	job, spare := names[0], names[1]
	w.runners.SetRunner(job, true, true)
	w.runners.Misreport(job, false, false) // its job runs, listed offline: the pool never learns it took one
	refused := false
	w.runners.AfterRemove(func(name string, err error) {
		if name != job || !errors.Is(err, github.ErrJobRunning) || refused {
			return
		}
		refused = true
		w.runners.SetRunner(job, true, false) // completed, still listed
		w.pool.JobCompleted(job)
		w.pool.SetDemand(0)
	})
	for range 24 { // 12 minutes: the pool asks to remove the offline runner's registration
		w.clock.advance(30 * time.Second)
		w.round()
	}
	if !refused {
		t.Fatal("the pool never asked to remove the runner's registration")
	}
	w.round()
	if names := w.names(); !slices.Contains(names, spare) || !slices.Contains(names, job) {
		t.Fatalf("machines = %v, want the spare %s and %s, which powers off", names, spare, job)
	}
	if got := w.counter(w.metrics.Deletions, "surplus"); got != 0 {
		t.Errorf("surplus deletions = %v, want 0", got)
	}
	w.finishJob(job)
	w.round()
	if names := w.names(); !slices.Equal(names, []string{spare}) {
		t.Fatalf("machines = %v, want the spare %s alone", names, spare)
	}
}

// A cloud that can't tell a machine's power state reports it pending. A machine whose job completed and whose
// registration is gone, reported pending, gets the registration timeout from the completion to power off, and is
// never taken for one whose runner never came online.
func TestAPendingMachineWhoseJobCompletedIsLeftToPowerOff(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	name := w.startJob()
	w.round() // the pool sees it busy
	w.clock.advance(15 * time.Minute)
	w.round()
	w.pool.JobCompleted(name)
	w.runners.Finish(name)
	w.machines.SetState(name, plan.Pending)
	w.pool.SetDemand(0)
	for range 19 {
		w.round()
		w.clock.advance(30 * time.Second)
	}
	w.round()
	w.expectMachines(1)
	w.clock.advance(time.Minute)
	w.round()
	w.expectMachines(0)
	if got := w.counter(w.metrics.Deletions, "finished"); got != 1 {
		t.Errorf("finished deletions = %v, want 1", got)
	}
	if got := w.counter(w.metrics.Deletions, "unregistered") + w.counter(w.metrics.Deletions, "offline"); got != 0 {
		t.Errorf("unregistered and offline deletions = %v, want 0", got)
	}
}

// A round decides on the runners it observed; GitHub answers the removal of an idle runner's registration later. If
// meanwhile the runner took a job, GitHub refuses while the job runs, and accepts once it completed: then the machine
// is in its post-job work, and is left to power off without its registration rather than deleted.
func TestASurplusRunnerThatTakesAJobBeforeGitHubAnswersKeepsItsMachine(t *testing.T) {
	for _, completed := range []bool{false, true} {
		t.Run(fmt.Sprintf("completed=%v", completed), func(t *testing.T) {
			w := newWorld(t)
			w.pool.SetDemand(2)
			w.round()
			w.boot()
			names := w.names()
			took, idle := names[0], names[1]
			w.runners.BeforeRemove(func(name string) {
				if name != took {
					return
				}
				w.pool.JobTaken(took)
				w.runners.SetRunner(took, true, !completed)
				if completed {
					w.pool.JobCompleted(took)
				}
			})
			w.pool.SetDemand(0)
			w.round()
			if names := w.names(); !slices.Equal(names, []string{took}) {
				t.Fatalf("machines = %v, want %s alone", names, took)
			}
			if got := w.counter(w.metrics.Deletions, "surplus"); got != 1 {
				t.Errorf("surplus deletions = %v, want 1 (%s)", got, idle)
			}
			w.runners.BeforeRemove(nil)
			// Its job's end, as each case has it: the registration gone; then the machine powers off.
			w.runners.Finish(took)
			w.clock.advance(time.Minute)
			w.round()
			w.expectMachines(1)
			w.machines.SetState(took, plan.Stopped)
			w.round()
			w.expectMachines(0)
			if got := w.counter(w.metrics.Deletions, "finished"); got != 1 {
				t.Errorf("finished deletions = %v, want 1", got)
			}
		})
	}
}

func TestRestartKeepsWorkAndCleansUp(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(3)
	w.round()
	w.boot()
	names := w.names()
	busy, done, idle := names[0], names[1], names[2]
	w.runners.SetRunner(busy, true, true)
	w.runners.Finish(done)
	w.machines.SetState(done, plan.Stopped)
	orphan := naming.New("ci", "build", w.clock.now())
	if _, err := w.runners.JITConfig(context.Background(), orphan); err != nil {
		t.Fatal(err)
	}

	w.restart()
	w.clock.advance(11 * time.Minute)
	w.round() // demand unknown: cleans up, creates and scales down nothing
	if got := strings.Join(w.names(), ","); got != strings.Join([]string{busy, idle}, ",") {
		t.Fatalf("machines after restart = %s, want %s,%s", got, busy, idle)
	}
	w.expectRunners(2)

	w.pool.SetDemand(1) // the busy runner's job
	w.round()
	if got := strings.Join(w.names(), ","); got != busy {
		t.Fatalf("machines = %s, want %s", got, busy)
	}
}

func TestGitHubDownStillDeletesFinishedAndExpiredMachines(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(3)
	w.round()
	w.boot()
	names := w.names()
	w.machines.SetState(names[0], plan.Stopped)
	w.clock.advance(settings.MaxLifetime - time.Minute)
	w.runners.SetRunner(names[2], true, true)
	w.machines.Fail("create", errors.New("not reached")) // keep creation out of the picture
	w.restart()
	w.clock.advance(2 * time.Minute)
	w.runners.Fail("list", errors.New("github unavailable"))
	w.round()
	w.expectMachines(0)
}

func TestCloudListFailureDoesNothing(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.machines.Fail("list", errors.New("cloud unavailable"))
	if _, err := w.pool.Round(context.Background()); err == nil {
		t.Fatal("round succeeded without a machine list")
	}
	w.expectMachines(0)
	w.expectRunners(0)
	if !w.pool.LastSuccess().IsZero() {
		t.Error("a failed round counted as a success")
	}
}

func TestDrain(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(2)
	w.round()
	w.boot()
	names := w.names()
	w.runners.SetRunner(names[0], true, true)
	w.pool.SetDraining(true)
	w.round()
	if got := strings.Join(w.names(), ","); got != names[0] {
		t.Fatalf("machines while draining = %s, want only the busy %s", got, names[0])
	}
	w.runners.Finish(names[0])
	w.machines.SetState(names[0], plan.Stopped)
	w.round()
	w.expectMachines(0)
	w.expectRunners(0)
}

func TestRunStopsWithItsContext(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.pool.Run(ctx)
		close(done)
	}()
	w.pool.SetDemand(1)
	deadline := time.After(5 * time.Second)
	for len(w.machineList()) == 0 {
		select {
		case <-deadline:
			t.Fatal("no machine created by Run")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestListeningIsAGaugeOfThePool(t *testing.T) {
	w := newWorld(t)
	for _, on := range []bool{false, true, false} {
		w.pool.SetListening(on)
		want := 0.0
		if on {
			want = 1
		}
		if got := testutil.ToFloat64(w.metrics.Listening.WithLabelValues(settings.Name)); got != want {
			t.Errorf("after SetListening(%v): matchstick_listening = %v, want %v", on, got, want)
		}
	}
}

// idleSettings keeps one spare while the pool has a job and for 30 minutes after its last.
func idleSettings() pool.Settings {
	s := settings
	s.Limits.Spares = 1
	s.Limits.IdleTimeout = plan.Duration(30 * time.Minute)
	return s
}

// startJob gives a job to one of the pool's online, idle runners, as GitHub would, and returns its machine. It fails
// the test if no runner is ready: the job would wait for a machine.
func (w *world) startJob() string {
	w.t.Helper()
	for _, r := range w.runnerList() {
		if r.Online && !r.Busy {
			w.runners.SetRunner(r.Name, true, true)
			return r.Name
		}
	}
	w.t.Fatalf("no idle runner ready for the job; machines %v", w.names())
	return ""
}

// finishJob ends the job on a machine: GitHub removes the ephemeral registration and the image powers it off.
func (w *world) finishJob(name string) {
	w.runners.Finish(name)
	w.machines.SetState(name, plan.Stopped)
}

func (w *world) gauge(g *prometheus.GaugeVec) float64 {
	return testutil.ToFloat64(g.WithLabelValues(w.settings.Name))
}

func TestJobsInARowEachStartOnAnIdleMachineAndThePoolEmptiesWhenQuiet(t *testing.T) {
	w := newWorldWith(t, idleSettings())
	w.pool.SetDemand(0)
	w.round()
	w.expectMachines(0) // a pool that has had no job holds nothing

	// The first job waits for its machine; the pool makes a spare with it.
	w.pool.SetDemand(1)
	w.round()
	w.expectMachines(2)
	w.boot()
	job := w.startJob()

	const jobs = 5
	for i := range jobs {
		w.clock.advance(4 * time.Minute) // the job runs
		w.finishJob(job)
		w.pool.SetDemand(0)
		w.round()
		w.expectMachines(1) // the finished machine goes; the spare stays
		if got := w.gauge(w.metrics.Spares); got != 1 {
			t.Fatalf("matchstick_spares = %v between jobs, want 1", got)
		}
		if i == jobs-1 {
			break
		}
		// The workflow's next job: it starts on the spare at once, and the round makes the next spare.
		w.clock.advance(time.Minute)
		w.pool.SetDemand(1)
		job = w.startJob()
		w.round()
		w.expectMachines(2)
		w.boot()
	}

	// The idle timeout counts from the end of the last job.
	w.clock.advance(29 * time.Minute)
	w.round()
	w.expectMachines(1)
	w.clock.advance(time.Minute)
	d := w.round()
	w.expectMachines(0)
	w.expectRunners(0)
	if d.Spares.Reason != plan.SparesQuiet || w.gauge(w.metrics.Spares) != 0 {
		t.Errorf("spares %+v, gauge %v: want quiet, 0", d.Spares, w.gauge(w.metrics.Spares))
	}
	// One machine per job, and one spare that ran nothing.
	if got := w.counter(w.metrics.Creations); got != jobs+1 {
		t.Errorf("creations = %v, want %d", got, jobs+1)
	}
	if got := w.counter(w.metrics.Deletions, "surplus"); got != 1 {
		t.Errorf("surplus deletions = %v, want 1", got)
	}
}

func TestAPoolWithoutAnIdleTimeoutKeepsItsSparesWhenQuiet(t *testing.T) {
	s := settings
	s.Limits.Spares = 1
	w := newWorldWith(t, s)
	w.pool.SetDemand(0)
	w.round()
	w.boot()
	w.clock.advance(2 * time.Hour)
	w.round()
	w.expectMachines(1)
}

func TestRestartInAnIdleWindowKeepsTheSparesForTheWindowTheCloudShows(t *testing.T) {
	w := newWorldWith(t, idleSettings())
	start := w.clock.now()
	w.pool.SetDemand(1)
	w.round() // the job's machine and a spare, both made now
	w.boot()
	job := w.startJob()
	w.clock.advance(5 * time.Minute)
	w.finishJob(job)
	w.pool.SetDemand(0)
	w.round()
	w.expectMachines(1)
	spare := w.names()[0]

	// The new process has seen no job. The spare, made with the last job, stands in for it: the window ends 30
	// minutes after the spare's creation, 5 minutes (the last job's run) before the end the old process knew.
	w.clock.advance(5 * time.Minute)
	w.restart()
	w.pool.SetDemand(0)
	d := w.round()
	if d.Spares.Reason != plan.SparesRecent || !d.Spares.Until.Equal(start.Add(30*time.Minute)) {
		t.Fatalf("spares after the restart %+v, want recent until %v", d.Spares, start.Add(30*time.Minute))
	}
	w.expectMachines(1)

	// Spot evicts the spare: it is replaced while the window is open, and the replacement does not extend it.
	if err := w.machines.Delete(context.Background(), spare); err != nil {
		t.Fatal(err)
	}
	w.clock.advance(5 * time.Minute)
	w.round()
	w.expectMachines(1)
	w.boot()
	w.clock.advance(15 * time.Minute) // 30 minutes after the spare's creation
	w.round()
	w.expectMachines(0)
}

func TestJobStartupIsAHistogramPerPool(t *testing.T) {
	w := newWorld(t)
	w.pool.JobStarted(85 * time.Second)
	w.pool.JobStarted(3 * time.Second)
	want := `
# HELP matchstick_job_startup_seconds Time from GitHub assigning a job to the pool's scale set to assigning it to one of the pool's runners, as GitHub's job-started messages give both times.
# TYPE matchstick_job_startup_seconds histogram
matchstick_job_startup_seconds_bucket{pool="build",le="1"} 0
matchstick_job_startup_seconds_bucket{pool="build",le="2"} 0
matchstick_job_startup_seconds_bucket{pool="build",le="5"} 1
matchstick_job_startup_seconds_bucket{pool="build",le="10"} 1
matchstick_job_startup_seconds_bucket{pool="build",le="15"} 1
matchstick_job_startup_seconds_bucket{pool="build",le="20"} 1
matchstick_job_startup_seconds_bucket{pool="build",le="30"} 1
matchstick_job_startup_seconds_bucket{pool="build",le="45"} 1
matchstick_job_startup_seconds_bucket{pool="build",le="60"} 1
matchstick_job_startup_seconds_bucket{pool="build",le="90"} 2
matchstick_job_startup_seconds_bucket{pool="build",le="120"} 2
matchstick_job_startup_seconds_bucket{pool="build",le="180"} 2
matchstick_job_startup_seconds_bucket{pool="build",le="240"} 2
matchstick_job_startup_seconds_bucket{pool="build",le="300"} 2
matchstick_job_startup_seconds_bucket{pool="build",le="600"} 2
matchstick_job_startup_seconds_bucket{pool="build",le="1200"} 2
matchstick_job_startup_seconds_bucket{pool="build",le="+Inf"} 2
matchstick_job_startup_seconds_sum{pool="build"} 88
matchstick_job_startup_seconds_count{pool="build"} 2
`
	if err := testutil.CollectAndCompare(w.metrics.JobStartup, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}

// A machine that stopped and stays (its deletion refused, then under way and never finishing) is the pool's deletion
// wait while other machines' jobs come and go; it is 0 again once the machine is gone. A restart counts from its own
// first sight.
func TestDeletionWaitIsTheLongestAMachineStaysAfterItStopped(t *testing.T) {
	w := newWorld(t)
	w.pool.SetDemand(1)
	w.round()
	w.boot()
	stuck := w.startJob()
	w.finishJob(stuck)
	w.machines.Fail("delete", errors.New("refused"))
	w.round()
	if got := w.gauge(w.metrics.DeletionWait); got != 0 {
		t.Fatalf("deletion wait = %v, want 0 when first seen stopped", got)
	}

	w.clock.advance(time.Minute)
	w.machines.SetState(stuck, plan.Deleting) // the cloud took the deletion and never finishes it
	w.round()
	for i := range 4 {
		w.clock.advance(4 * time.Minute)
		w.boot()
		w.finishJob(w.startJob())
		w.round()
		if got := w.counter(w.metrics.Deletions, "finished"); got != float64(i+1) {
			t.Fatalf("finished deletions = %v, want %d: the other machines turn over", got, i+1)
		}
	}
	if got := w.gauge(w.metrics.DeletionWait); got != 17*60 {
		t.Fatalf("deletion wait = %v, want 1020 (17 minutes since it stopped)", got)
	}

	w.restart()
	w.round()
	if got := w.gauge(w.metrics.DeletionWait); got != 0 {
		t.Fatalf("deletion wait after a restart = %v, want 0", got)
	}
	w.clock.advance(time.Minute)
	w.round()
	if got := w.gauge(w.metrics.DeletionWait); got != 60 {
		t.Fatalf("deletion wait = %v, want 60", got)
	}

	if err := w.machines.Delete(context.Background(), stuck); err != nil {
		t.Fatal(err)
	}
	w.round()
	if got := w.gauge(w.metrics.DeletionWait); got != 0 {
		t.Fatalf("deletion wait = %v, want 0 once the machine is gone", got)
	}
}

// A machine whose job ended is left to power off: while it still runs, within the registration timeout, it is not
// waiting to be deleted; once the cloud reports it stopped, and it is still there, it is.
func TestDeletionWaitStartsWhenAMachineWhoseJobEndedStops(t *testing.T) {
	w := newWorld(t)
	name := w.longJobs(1)[0]
	w.round()
	w.clock.advance(5 * time.Minute)
	w.round()
	w.expectMachines(1)
	if got := w.gauge(w.metrics.DeletionWait); got != 0 {
		t.Fatalf("deletion wait = %v, want 0 while the machine shuts down", got)
	}

	w.machines.SetState(name, plan.Stopped)
	w.machines.Fail("delete", errors.New("refused"))
	w.round()
	w.clock.advance(time.Minute)
	w.machines.Fail("delete", errors.New("refused"))
	w.round()
	w.expectMachines(1)
	if got := w.gauge(w.metrics.DeletionWait); got != 60 {
		t.Fatalf("deletion wait = %v, want 60 a minute after it was first seen stopped", got)
	}
}
