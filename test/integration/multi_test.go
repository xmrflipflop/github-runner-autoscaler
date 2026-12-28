//go:build integration

package integration

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"github.com/google/uuid"

	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/controller"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	gh "github.com/xmrflipflop/github-runner-autoscaler/internal/github"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/telemetry"
)

// TestMultiScaleSetDockerOwnership verifies, on the real shared daemon,
// that two scale sets with identical remote scale set names and numeric IDs
// in different scopes only see and remove their own containers, and that a
// legacy (1.x) container is owned only by the scale set adopting legacy
// runners.
func TestMultiScaleSetDockerOwnership(t *testing.T) {
	cfg, _ := testEnv(t)
	cfg.ControllerInst = "integration-multi-" + uuid.NewString()[:8]
	p := newDaemon(t, cfg)
	ctx := context.Background()
	a := p.ForScaleSet(docker.Owner{LocalID: "repo-a", GitHubURL: "https://github.com/owner/repo-a", Name: "docker-ci"})
	b := p.ForScaleSet(docker.Owner{LocalID: "repo-b", GitHubURL: "https://github.com/owner/repo-b", Name: "docker-ci"})
	a.SetScaleSetIdentity(7, "docker-ci")
	b.SetScaleSetIdentity(7, "docker-ci")

	idA, err := a.CreateRunner(ctx, "it-multi-a-"+uuid.NewString()[:8], "jit-a", "")
	if err != nil {
		t.Fatalf("CreateRunner a: %v", err)
	}
	t.Cleanup(func() { _ = a.Remove(context.WithoutCancel(ctx), idA) })
	idB, err := b.CreateRunner(ctx, "it-multi-b-"+uuid.NewString()[:8], "jit-b", "")
	if err != nil {
		t.Fatalf("CreateRunner b: %v", err)
	}
	t.Cleanup(func() { _ = b.Remove(context.WithoutCancel(ctx), idB) })

	listed := func(v *docker.ScaleSetProvisioner) []string {
		t.Helper()
		list, err := v.ListManaged(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, s := range list {
			ids = append(ids, s.ID)
		}
		return ids
	}
	if got := listed(a); len(got) != 1 || got[0] != idA {
		t.Fatalf("repo-a lists %v, want only its own container", got)
	}
	if got := listed(b); len(got) != 1 || got[0] != idB {
		t.Fatalf("repo-b lists %v, want only its own container", got)
	}
	if err := a.Remove(ctx, idB); err == nil {
		t.Fatal("repo-a removed repo-b's container")
	}
	if running, err := b.IsRunning(ctx, idB); err != nil || !running {
		t.Fatalf("repo-b's container must survive a cross-scale-set removal attempt: running=%v err=%v", running, err)
	}
	all, err := p.ListAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("ListAll = %d containers, want both scale sets' containers", len(all))
	}

	// A legacy 1.x container: managed + instance + remote scale set labels,
	// no local ID.
	cl, err := client.NewClientWithOpts(client.WithHost(cfg.DockerHost), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	resp, err := cl.ContainerCreate(ctx, &container.Config{
		Image: cfg.RunnerImage,
		Labels: map[string]string{
			docker.LabelManaged: "true", docker.LabelInstance: cfg.ControllerInst,
			docker.LabelScaleSet: "7", docker.LabelScaleSetName: "docker-ci", docker.LabelRunner: "runner-legacy",
		},
	}, nil, nil, nil, "it-multi-legacy-"+uuid.NewString()[:8])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cl.ContainerRemove(context.WithoutCancel(ctx), resp.ID, container.RemoveOptions{Force: true})
	})
	if err := a.Remove(ctx, resp.ID); err == nil {
		t.Fatal("a non-adopting scale set removed a legacy container")
	}
	adopter := p.ForScaleSet(docker.Owner{LocalID: "default", GitHubURL: "https://github.com/owner/legacy", Name: "docker-ci", AdoptLegacy: true})
	if got := listed(adopter); len(got) != 1 || got[0] != resp.ID {
		t.Fatalf("legacy adopter lists %v, want the legacy container only", got)
	}
}

// simGitHub simulates the GitHub side of one scale set (resolution, message
// sessions with fixed demand, JIT configuration, online/idle runner status
// and deregistration).
type simGitHub struct {
	remoteID int
	demand   int

	// churn makes every poll complete the jobs of all runners issued so
	// far (they finish, their containers are removed, capacity frees).
	churn atomic.Bool

	mu        sync.Mutex
	sessions  int
	maxCap    int
	jit       int
	issued    []string
	completed map[string]bool
	dereg     []string
}

func (s *simGitHub) EnsureScaleSet(context.Context) (*scaleset.RunnerScaleSet, error) {
	return &scaleset.RunnerScaleSet{ID: s.remoteID, Name: "docker-ci"}, nil
}

func (s *simGitHub) OpenSession(context.Context, int, string) (gh.MessageSession, error) {
	s.mu.Lock()
	s.sessions++
	s.mu.Unlock()
	return &simSession{gh: s}, nil
}

func (s *simGitHub) SetScaleSetID(int) {}

func (s *simGitHub) GenerateJITConfig(_ context.Context, _ int, name string) (string, error) {
	s.mu.Lock()
	s.jit++
	s.issued = append(s.issued, name)
	s.mu.Unlock()
	return "simulated-jit-" + name, nil
}

func (s *simGitHub) RunnerStatus(context.Context, string) (gh.RunnerStatus, error) {
	return gh.RunnerStatus{Exists: true, ID: 1, Online: true}, nil
}

func (s *simGitHub) DeregisterRunner(_ context.Context, name string, _ int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dereg = append(s.dereg, name)
	return true, nil
}

// simSession reports the scale set's fixed demand on every poll.
type simSession struct {
	gh *simGitHub
	n  int
}

func (s *simSession) GetMessage(ctx context.Context, _, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	s.gh.mu.Lock()
	if maxCapacity > s.gh.maxCap {
		s.gh.maxCap = maxCapacity
	}
	s.gh.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(50 * time.Millisecond):
	}
	s.n++
	s.gh.mu.Lock()
	demand := s.gh.demand
	s.gh.mu.Unlock()
	msg := &scaleset.RunnerScaleSetMessage{MessageID: s.n, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: demand}}
	if s.gh.churn.Load() {
		s.gh.mu.Lock()
		if s.gh.completed == nil {
			s.gh.completed = map[string]bool{}
		}
		for _, name := range s.gh.issued {
			if !s.gh.completed[name] {
				s.gh.completed[name] = true
				msg.JobCompletedMessages = append(msg.JobCompletedMessages, &scaleset.JobCompleted{RunnerName: name, Result: "succeeded"})
			}
		}
		s.gh.mu.Unlock()
	}
	return msg, nil
}

func (s *simSession) DeleteMessage(context.Context, int) error { return nil }
func (s *simSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	return ids, nil
}
func (s *simSession) Session() scaleset.RunnerScaleSetSession {
	s.gh.mu.Lock()
	demand := s.gh.demand
	s.gh.mu.Unlock()
	return scaleset.RunnerScaleSetSession{SessionID: uuid.New(), Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: demand}}
}
func (s *simSession) Close(context.Context) error { return nil }

// multiDeployment is one controller incarnation on the real daemon.
type multiDeployment struct {
	mgr     *controller.Manager
	metrics *telemetry.Metrics
	cancel  context.CancelFunc
	done    chan error
}

func multiConfig(t *testing.T, base *config.Config, stateDir string, scaleSets ...config.ScaleSet) *config.Config {
	t.Helper()
	cfg := *base
	cfg.Source = config.SourceFile
	cfg.StateDir = stateDir
	cfg.Global = config.Global{MaxRunners: 3, MaxConcurrentProvisioning: 3, Scheduling: config.SchedulingRoundRobin, MaxProbeSlots: config.DefaultMaxProbeSlots}
	cfg.ScaleSets = scaleSets
	return &cfg
}

func scaleSetCfg(t *testing.T, id string, maxRunners int) config.ScaleSet {
	t.Helper()
	scope, err := config.ParseScope("https://github.com/owner/" + id)
	if err != nil {
		t.Fatal(err)
	}
	return config.ScaleSet{
		ID: id, Scope: scope, Name: "docker-ci", RunnerGroup: "Default", Authentication: "app",
		MaxRunners: maxRunners, MaxConcurrentProvisioning: maxRunners,
		RegistrationTimeout: time.Minute, IdleTimeout: time.Hour, MaxLifetime: time.Hour,
	}
}

// startDeployment wires the real controller exactly like main.go, with the
// real Docker provisioner and a simulated GitHub side per scale set.
// startDeployment starts one controller incarnation; an optional duration
// overrides the reconciliation interval.
func startDeployment(t *testing.T, cfg *config.Config, sims map[string]*simGitHub, interval ...time.Duration) (*multiDeployment, error) {
	t.Helper()
	registry := security.NewSecretRegistry()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		logger = slog.New(slog.NewTextHandler(os.Stdout, nil))
	}
	store, err := state.Open(cfg.StateDir, cfg.ControllerInst)
	if err != nil {
		return nil, err
	}
	p, err := docker.NewProvisioner(context.Background(), cfg, registry, logger)
	if err != nil {
		return nil, err
	}
	t.Cleanup(p.Close)
	deps := controller.Deps{Config: cfg, Daemon: p, Store: store, Registry: registry, Logger: logger, Metrics: telemetry.New()}
	if len(interval) > 0 {
		deps.ReconcileInterval = interval[0]
	}
	for _, ss := range cfg.ScaleSets {
		deps.ScaleSets = append(deps.ScaleSets, controller.ScaleSetDeps{
			Config:      ss,
			GitHub:      sims[ss.ID],
			Provisioner: p.ForScaleSet(docker.Owner{LocalID: ss.ID, GitHubURL: ss.Scope.Key(), Name: ss.Name, AdoptLegacy: ss.AdoptLegacyRunners}),
		})
	}
	mgr, err := controller.NewManager(deps)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &multiDeployment{mgr: mgr, metrics: deps.Metrics, cancel: cancel, done: make(chan error, 1)}
	go func() { d.done <- mgr.Run(ctx) }()
	return d, nil
}

func (d *multiDeployment) stop(t *testing.T) {
	t.Helper()
	d.cancel()
	select {
	case err := <-d.done:
		if err != nil {
			t.Fatalf("controller Run: %v", err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("controller did not stop")
	}
}

// instanceContainers counts the managed containers of the instance per
// local scale set ID.
func instanceContainers(ctx context.Context, cl *client.Client, instance string) (map[string]int, int, error) {
	f := filters.NewArgs()
	f.Add("label", docker.LabelManaged+"=true")
	f.Add("label", docker.LabelInstance+"="+instance)
	list, err := cl.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
	if err != nil {
		return nil, 0, err
	}
	by := map[string]int{}
	for _, c := range list {
		by[c.Labels[docker.LabelLocalID]]++
	}
	return by, len(list), nil
}

// instanceContainerIDs maps every managed container of the instance to its
// local scale set ID.
func instanceContainerIDs(ctx context.Context, cl *client.Client, instance string) (map[string]string, error) {
	f := filters.NewArgs()
	f.Add("label", docker.LabelManaged+"=true")
	f.Add("label", docker.LabelInstance+"="+instance)
	list, err := cl.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, c := range list {
		out[c.ID] = c.Labels[docker.LabelLocalID]
	}
	return out, nil
}

// stillExists reports whether a container exists (gone=true when the
// daemon reports it absent).
func stillExists(ctx context.Context, cl *client.Client, id string) (exists, gone bool) {
	_, err := cl.ContainerInspect(ctx, id)
	if err != nil {
		return false, cerrdefs.IsNotFound(err)
	}
	return true, false
}

// TestMultiScaleSetControllerOnRealDaemon runs the real controller with
// three scale sets (global limit 3; limits 2, 2 and 1; identical remote
// scale set names and numeric IDs) against the real rootless daemon, with
// GitHub simulated. All three sessions demand more than the global limit at
// once. It verifies, by sampling the daemon itself, that the global and
// per-scale-set limits are never exceeded, that every scale set receives
// capacity, that a restart recovers every container into its own scale set
// without provisioning beyond the limits, and that removing a scale set that
// still owns a container from the configuration refuses startup.
func TestMultiScaleSetControllerOnRealDaemon(t *testing.T) {
	base, _ := testEnv(t)
	base.ControllerInst = "integration-ctrl-" + uuid.NewString()[:8]
	stateDir := t.TempDir()
	cl, err := client.NewClientWithOpts(client.WithHost(base.DockerHost), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cl.Close() }()
	t.Cleanup(func() {
		ctx := context.WithoutCancel(context.Background())
		f := filters.NewArgs()
		f.Add("label", docker.LabelInstance+"="+base.ControllerInst)
		list, _ := cl.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
		for _, c := range list {
			_ = cl.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
		}
	})

	scaleSets := []config.ScaleSet{scaleSetCfg(t, "repo-a", 2), scaleSetCfg(t, "repo-b", 2), scaleSetCfg(t, "repo-c", 1)}
	limits := map[string]int{"repo-a": 2, "repo-b": 2, "repo-c": 1}
	sims := map[string]*simGitHub{
		"repo-a": {remoteID: 7, demand: 5},
		"repo-b": {remoteID: 7, demand: 5},
		"repo-c": {remoteID: 7, demand: 5},
	}
	cfg := multiConfig(t, base, stateDir, scaleSets...)

	// Sample the daemon continuously for limit violations.
	var maxTotal atomic.Int32
	maxBy := sync.Map{}
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			by, total, err := instanceContainers(context.Background(), cl, base.ControllerInst)
			if err != nil {
				continue
			}
			if int32(total) > maxTotal.Load() {
				maxTotal.Store(int32(total))
			}
			for id, n := range by {
				prev, _ := maxBy.LoadOrStore(id, n)
				if n > prev.(int) {
					maxBy.Store(id, n)
				}
			}
		}
	}()

	d, err := startDeployment(t, cfg, sims)
	if err != nil {
		t.Fatal(err)
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	full := func() bool {
		_, total, err := instanceContainers(context.Background(), cl, base.ControllerInst)
		return err == nil && total == 3
	}
	waitFor("the global limit to be used", full)

	// Without freed capacity nothing moves (running jobs are never
	// preempted). Let jobs complete continuously: freed slots rotate
	// between the scale sets, so every one of them is served.
	for _, s := range sims {
		s.churn.Store(true)
	}
	waitFor("every scale set to receive runners while jobs complete", func() bool {
		for id := range limits {
			if v, ok := maxBy.Load(id); !ok || v.(int) == 0 {
				return false
			}
		}
		return true
	})
	for _, s := range sims {
		s.churn.Store(false)
	}
	waitFor("the global limit to be used again", full)
	time.Sleep(2 * time.Second) // keep the sessions demanding for a while
	served := 0
	for _, s := range sims {
		s.mu.Lock()
		served += s.jit
		s.mu.Unlock()
	}
	for id, s := range sims {
		s.mu.Lock()
		if s.maxCap > limits[id] {
			t.Errorf("scale set %s advertised %d, above its limit %d", id, s.maxCap, limits[id])
		}
		s.mu.Unlock()
	}
	d.stop(t)

	// Snapshot AFTER the controller stopped: a job completion delivered
	// while it was stopping may legitimately have removed a container
	// (drain completes pending cleanup), freeing capacity. Taking the
	// snapshot earlier made this test flaky (main run 52188538089).
	before, err := instanceContainerIDs(context.Background(), cl, base.ControllerInst)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("runners provisioned across scale sets: %d; containers after stop %v", served, before)

	// Restart on the same state directory and daemon: every container that
	// existed is recovered into its own scale set (and only there); capacity
	// freed during the stop may be reused, never beyond the limits (the
	// sampler checks the daemon throughout).
	d, err = startDeployment(t, cfg, sims)
	if err != nil {
		t.Fatal(err)
	}
	waitFor("recovery", d.mgr.Ready)
	time.Sleep(2 * time.Second)
	tracked := map[string]string{}
	for _, c := range d.mgr.ScaleSets() {
		for _, r := range c.Tracked() {
			if r.ContainerID != "" {
				tracked[r.ContainerID] = c.ID()
			}
		}
	}
	for id, local := range before {
		got, ok := tracked[id]
		if !ok {
			if _, gone := stillExists(context.Background(), cl, id); gone {
				continue // completed and removed after the restart
			}
			t.Errorf("after restart container %s of %s is not tracked", id[:12], local)
			continue
		}
		if got != local {
			t.Errorf("after restart container %s of %s is tracked by %s", id[:12], local, got)
		}
	}
	d.stop(t)
	close(stop)
	<-sampled

	if got := maxTotal.Load(); got > 3 {
		t.Errorf("global limit 3 exceeded on the daemon: %d containers at once", got)
	}
	maxBy.Range(func(k, v any) bool {
		if v.(int) > limits[k.(string)] {
			t.Errorf("scale set %s limit %d exceeded on the daemon: %d containers at once", k, limits[k.(string)], v)
		}
		return true
	})

	// Removing repo-c from the configuration while it still owns a
	// container refuses startup with actionable instructions and touches
	// nothing. Make sure repo-c owns one (the allocation after the restart
	// depends on which scale set reused freed capacity).
	if by, _, err := instanceContainers(context.Background(), cl, base.ControllerInst); err != nil {
		t.Fatal(err)
	} else if by["repo-c"] == 0 {
		v := newDaemon(t, cfg).ForScaleSet(docker.Owner{LocalID: "repo-c", GitHubURL: scaleSets[2].Scope.Key(), Name: scaleSets[2].Name})
		v.SetScaleSetIdentity(7, "docker-ci")
		if _, err := v.CreateRunner(context.Background(), "it-repo-c-"+uuid.NewString()[:8], "jit", ""); err != nil {
			t.Fatal(err)
		}
	}
	beforeRefusal, _, err := instanceContainers(context.Background(), cl, base.ControllerInst)
	if err != nil {
		t.Fatal(err)
	}
	reduced := multiConfig(t, base, stateDir, scaleSets[0], scaleSets[1])
	d, err = startDeployment(t, reduced, sims)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-d.done:
		if err == nil || !strings.Contains(err.Error(), `"repo-c"`) || !strings.Contains(err.Error(), "max_runners: 0") {
			t.Fatalf("startup with a removed scale set owning runners = %v, want an actionable refusal", err)
		}
	case <-time.After(time.Minute):
		d.cancel()
		t.Fatal("startup was not refused")
	}
	d.cancel()
	final, _, err := instanceContainers(context.Background(), cl, base.ControllerInst)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(final) != fmt.Sprint(beforeRefusal) {
		t.Fatalf("refused startup changed containers: %v -> %v", beforeRefusal, final)
	}
}
