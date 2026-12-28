//go:build integration

package integration

import (
	"context"
	"os"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"github.com/google/uuid"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/controller"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/state"
)

// remediationEnv returns a daemon client and a configuration with a fresh
// instance ID and state directory, removing the instance's containers at
// the end.
func remediationEnv(t *testing.T, prefix string) (*config.Config, *client.Client, string) {
	t.Helper()
	base, _ := testEnv(t)
	base.ControllerInst = prefix + "-" + uuid.NewString()[:8]
	cl, err := client.NewClientWithOpts(client.WithHost(base.DockerHost), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(context.Background())
		f := filters.NewArgs()
		f.Add("label", docker.LabelInstance+"="+base.ControllerInst)
		list, _ := cl.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
		for _, c := range list {
			_ = cl.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
		}
		_ = cl.Close()
	})
	return base, cl, t.TempDir()
}

func eventually(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func trackedRecord(mgr *controller.Manager, scaleSet, runner string) (string, bool) {
	c, ok := mgr.ScaleSet(scaleSet)
	if !ok {
		return "", false
	}
	r, ok := c.Tracked()[runner]
	return r.ContainerID, ok
}

// TestAmbiguousIntentAndQuarantineOnRealDaemon verifies on the real
// rootless daemon, with GitHub simulated:
//
//   - an unresolved provisioning intent persisted before a restart keeps its
//     reservation (global limit 1: nothing else is provisioned) and its
//     container, created late, is re-attached to it from the shared
//     inventory - one container, counted once;
//   - a container with incomplete ownership labels appearing at runtime is
//     quarantined: counted, never removed (even though it is not running),
//     never adopted.
func TestAmbiguousIntentAndQuarantineOnRealDaemon(t *testing.T) {
	base, cl, stateDir := remediationEnv(t, "integration-ambiguous")
	ss := scaleSetCfg(t, "repo-a", 1)
	cfg := multiConfig(t, base, stateDir, ss)
	cfg.Global.MaxRunners, cfg.Global.MaxConcurrentProvisioning = 1, 1
	ctx := context.Background()

	// State of a crashed controller: identity resolved (remote ID 7), and a
	// provisioning intent whose container creation may still be in flight.
	st, err := state.Open(stateDir, cfg.ControllerInst)
	if err != nil {
		t.Fatal(err)
	}
	st.SetIdentity("repo-a", state.Identity{GitHubURL: ss.Scope.Key(), Name: ss.Name, RemoteID: 7})
	inflight := "runner-inflight-" + uuid.NewString()[:8]
	st.ScaleSet("repo-a").Upsert(state.RunnerRecord{Name: inflight, Phase: state.PhaseProvisioning})
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}

	sims := map[string]*simGitHub{"repo-a": {remoteID: 7, demand: 1}}
	d, err := startDeployment(t, cfg, sims, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer d.stop(t)
	eventually(t, "recovery", time.Minute, d.mgr.Ready)
	time.Sleep(2 * time.Second) // several reconciliation passes
	if _, total, err := instanceContainers(ctx, cl, cfg.ControllerInst); err != nil || total != 0 {
		t.Fatalf("containers = %d (err %v), want none: the unresolved intent holds the only slot", total, err)
	}
	if id, ok := trackedRecord(d.mgr, "repo-a", inflight); !ok || id != "" {
		t.Fatalf("intent not held across the restart: tracked=%v container=%q", ok, id)
	}

	// The delayed creation completes in the daemon.
	view := newDaemon(t, cfg).ForScaleSet(docker.Owner{LocalID: "repo-a", GitHubURL: ss.Scope.Key(), Name: ss.Name})
	view.SetScaleSetIdentity(7, ss.Name)
	late, err := view.CreateRunner(ctx, inflight, "jit-late", "")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the late container to be re-attached to its reservation", time.Minute, func() bool {
		id, ok := trackedRecord(d.mgr, "repo-a", inflight)
		return ok && id == late
	})
	time.Sleep(time.Second)
	if _, total, _ := instanceContainers(ctx, cl, cfg.ControllerInst); total != 1 {
		t.Fatalf("containers = %d, want exactly the late container", total)
	}

	// A container with incomplete ownership (no scope label) appears.
	resp, err := cl.ContainerCreate(ctx, &container.Config{
		Image: cfg.RunnerImage,
		Labels: map[string]string{
			docker.LabelManaged: "true", docker.LabelInstance: cfg.ControllerInst, docker.LabelLocalID: "repo-a",
			docker.LabelScaleSet: "7", docker.LabelScaleSetName: ss.Name, docker.LabelRunner: "runner-malformed",
		},
	}, nil, nil, nil, "it-malformed-"+uuid.NewString()[:8])
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the malformed container to be quarantined", time.Minute, func() bool {
		return d.metrics.Global().Quarantined == 1
	})
	time.Sleep(time.Second)
	if _, err := cl.ContainerInspect(ctx, resp.ID); cerrdefs.IsNotFound(err) {
		t.Fatal("quarantined container was removed")
	}
	if _, ok := trackedRecord(d.mgr, "repo-a", "runner-malformed"); ok {
		t.Fatal("quarantined container adopted")
	}
	if d.mgr.ReadinessDetails()[controller.ReadyScheduler] {
		t.Fatal("scheduler readiness must report the quarantine")
	}
	t.Logf("RESULT: intent held across restart, late container re-attached (%s), malformed container quarantined (global=%+v)", late[:12], d.metrics.Global())
}

// TestStateFailureBlocksProvisioningOnRealDaemon: when the state directory
// becomes unwritable nothing is provisioned (no durable intent), state is
// reported unhealthy, and provisioning resumes automatically once state is
// writable again.
func TestStateFailureBlocksProvisioningOnRealDaemon(t *testing.T) {
	base, cl, stateDir := remediationEnv(t, "integration-state")
	ss := scaleSetCfg(t, "repo-a", 2)
	cfg := multiConfig(t, base, stateDir, ss)
	ctx := context.Background()
	sim := &simGitHub{remoteID: 7, demand: 0}
	d, err := startDeployment(t, cfg, map[string]*simGitHub{"repo-a": sim}, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer d.stop(t)
	eventually(t, "readiness", time.Minute, d.mgr.Ready)

	if err := os.RemoveAll(stateDir); err != nil {
		t.Fatal(err)
	}
	sim.mu.Lock()
	sim.demand = 2
	sim.mu.Unlock()
	eventually(t, "state to be reported unhealthy", time.Minute, func() bool {
		return !d.mgr.ReadinessDetails()[controller.ReadyState]
	})
	time.Sleep(2 * time.Second)
	if _, total, _ := instanceContainers(ctx, cl, cfg.ControllerInst); total != 0 {
		t.Fatalf("containers = %d while state is unwritable, want none", total)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	eventually(t, "provisioning to resume", time.Minute, func() bool {
		_, total, _ := instanceContainers(ctx, cl, cfg.ControllerInst)
		return total == 2 && d.mgr.ReadinessDetails()[controller.ReadyState]
	})
	t.Log("RESULT: provisioning blocked while state was unwritable and resumed automatically")
}
