//go:build integration && limits

package integration

// Kernel enforcement of strict per-runner limits under load. Built only
// with the additional "limits" tag: it needs a rootless daemon WITH cgroup
// v2 controller delegation (memory, cpu, pids), which the nested rootless
// DinD daemon of the default deployment does not have (strict mode refuses
// to start there; see TestStrictModeResourceLimits). The resource-limits
// workflow runs it against a host rootless daemon under a delegated systemd
// user instance.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/config"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/docker"
	"github.com/xmrflipflop/github-runner-autoscaler/internal/security"
)

const (
	limitMemoryMiB = 256
	limitNanoCPUs  = 500_000_000 // 0.5 CPU
	limitPIDs      = 64
)

// loadResult is the outcome of one load container.
type loadResult struct {
	values map[string]string // key=value lines printed by the script
	output string
}

func TestStrictLimitsEnforcedUnderLoad(t *testing.T) {
	cfg, image := testEnv(t)
	cfg.RunnerResourceLimitMode = config.LimitModeStrict
	cfg.RunnerMemoryMiB = limitMemoryMiB
	cfg.RunnerNanoCPUs = limitNanoCPUs
	cfg.RunnerPIDsLimit = limitPIDs
	ctx := context.Background()

	// Strict mode must start: the daemon flags and the probe container's
	// effective cgroup values (memory, swap, cpu, pids) are verified here.
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	p, err := docker.NewProvisioner(ctx, cfg, security.NewSecretRegistry(), logger)
	if err != nil {
		t.Fatalf("strict mode refused to start; this daemon cannot enforce per-runner limits: %v", err)
	}
	t.Cleanup(p.Close)

	cl, err := client.NewClientWithOpts(client.WithHost(cfg.DockerHost), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })

	run := func(t *testing.T, script string) loadResult {
		t.Helper()
		return runUnderRunnerLimits(t, cl, p.RunnerHostConfig(), image, script)
	}

	t.Run("memory", func(t *testing.T) {
		// Control: an allocation well below the limit completes.
		ok := run(t, "dd if=/dev/zero of=/dev/null bs=64M count=1 2>/dev/null; echo dd_exit=$?")
		if ok.values["dd_exit"] != "0" {
			t.Fatalf("64 MiB allocation under a %d MiB limit failed: output=%q", limitMemoryMiB, ok.output)
		}
		// dd allocates and fills a bs-sized buffer: 512 MiB exceeds the
		// 256 MiB limit and, with swap disabled, cannot spill into swap.
		// The kernel OOM-kills dd (SIGKILL, 137); the shell survives and
		// reports the cgroup's own counters using builtins only.
		hog := run(t, `dd if=/dev/zero of=/dev/null bs=512M count=1 2>/dev/null; echo dd_exit=$?
read v < /sys/fs/cgroup/memory.swap.max; echo "swap_max=$v"
while read k v; do echo "events_$k=$v"; done < /sys/fs/cgroup/memory.events`)
		t.Logf("RESULT: 512 MiB allocation under a %d MiB limit: dd exit=%s, memory.events oom_kill=%s, memory.swap.max=%s",
			limitMemoryMiB, hog.values["dd_exit"], hog.values["events_oom_kill"], hog.values["swap_max"])
		if hog.values["dd_exit"] != "137" {
			t.Fatalf("512 MiB allocation was not killed (dd exit %q); output=%q", hog.values["dd_exit"], hog.output)
		}
		if n, _ := strconv.Atoi(hog.values["events_oom_kill"]); n == 0 {
			t.Fatalf("no OOM kill recorded in memory.events; output=%q", hog.output)
		}
		if hog.values["swap_max"] != "0" {
			t.Fatalf("memory.swap.max=%q, want 0 (no swap for runners); output=%q", hog.values["swap_max"], hog.output)
		}
	})

	t.Run("pids", func(t *testing.T) {
		// The spawner runs in a child shell: ash exits when fork fails. The
		// parent reads the counters with builtins only (no fork needed).
		script := `sh -c 'i=0; while [ $i -lt 200 ]; do sleep 60 & i=$((i+1)); done' 2>/dev/null
read cur < /sys/fs/cgroup/pids.current; echo "current=$cur"
read k n < /sys/fs/cgroup/pids.events; echo "events_$k=$n"`
		res := run(t, script)
		cur, _ := strconv.Atoi(res.values["current"])
		denied, _ := strconv.Atoi(res.values["events_max"])
		t.Logf("RESULT: pids.current=%d (limit %d), forks denied by pids.max=%d", cur, limitPIDs, denied)
		if cur == 0 || cur > limitPIDs {
			t.Fatalf("pids.current=%d, want 1..%d; output=%q", cur, limitPIDs, res.output)
		}
		if denied == 0 {
			t.Fatalf("200 background processes under a %d PID limit caused no denied forks; output=%q", limitPIDs, res.output)
		}
	})

	t.Run("cpu", func(t *testing.T) {
		// Two busy loops for ~5s want ~10 CPU-seconds on a multi-core host;
		// a 0.5 CPU quota allows ~2.5.
		script := `sh -c 'while :; do :; done' & a=$!
sh -c 'while :; do :; done' & b=$!
sleep 5
while read k v; do echo "$k=$v"; done < /sys/fs/cgroup/cpu.stat
kill $a $b`
		res := run(t, script)
		usage, _ := strconv.ParseInt(res.values["usage_usec"], 10, 64)
		throttled, _ := strconv.ParseInt(res.values["nr_throttled"], 10, 64)
		t.Logf("RESULT: cpu usage=%.2fs over ~5s with 2 busy loops (quota 0.5 CPU), nr_throttled=%d", float64(usage)/1e6, throttled)
		if throttled == 0 {
			t.Fatalf("busy loops were never throttled under a 0.5 CPU quota; output=%q", res.output)
		}
		if usage <= 0 || usage > 4_000_000 {
			t.Fatalf("cpu usage %dus over ~5s exceeds a 0.5 CPU quota; output=%q", usage, res.output)
		}
	})
}

// runUnderRunnerLimits runs script in a disposable, unmanaged container
// with the exact runner HostConfig (plus a private cgroup namespace so the
// container's own cgroup files are at /sys/fs/cgroup) and returns its
// result.
func runUnderRunnerLimits(t *testing.T, cl *client.Client, hc *container.HostConfig, image, script string) loadResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	hc.CgroupnsMode = container.CgroupnsModePrivate
	name := fmt.Sprintf("autoscaler-limits-%d", time.Now().UnixNano())
	resp, err := cl.ContainerCreate(ctx, &container.Config{
		Image:      image,
		User:       "1001:123",
		Entrypoint: []string{"/bin/sh", "-c", script},
		Labels:     map[string]string{docker.LabelManaged: "false"},
	}, hc, nil, nil, name)
	if err != nil {
		t.Fatalf("create load container: %v", err)
	}
	t.Cleanup(func() {
		_ = cl.ContainerRemove(context.Background(), resp.ID, container.RemoveOptions{Force: true})
	})
	if err := cl.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		t.Fatalf("start load container: %v", err)
	}
	statusCh, errCh := cl.ContainerWait(ctx, resp.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		t.Fatalf("wait for load container: %v", err)
	case <-statusCh:
	}

	logs, err := cl.ContainerLogs(ctx, resp.ID, container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		t.Fatalf("load container logs: %v", err)
	}
	defer func() { _ = logs.Close() }()
	var stdout, stderr strings.Builder
	if _, err := stdcopy.StdCopy(&stdout, &stderr, io.LimitReader(logs, 64*1024)); err != nil {
		t.Fatalf("decode load container logs: %v", err)
	}

	res := loadResult{values: map[string]string{}, output: stdout.String() + stderr.String()}
	for _, line := range strings.Split(stdout.String(), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			res.values[k] = v
		}
	}
	return res
}
