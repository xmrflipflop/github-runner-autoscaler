//go:build e2e

package e2e

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
)

// Expected runner identity in the official actions-runner image, as set by
// internal/docker (Config.User "1001:123", runner:docker).
const (
	runnerUser = "1001:123"
	runnerUID  = "1001"
)

// parseProcStatus parses /proc/<pid>/status into key -> trimmed value.
func parseProcStatus(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

// capMaskZero reports whether a hexadecimal capability mask is all zeros.
func capMaskZero(v string) (bool, error) {
	if v == "" {
		return false, fmt.Errorf("missing")
	}
	n, err := strconv.ParseUint(v, 16, 64)
	if err != nil {
		return false, fmt.Errorf("unparsable mask %q", v)
	}
	return n == 0, nil
}

// checkProcStatus verifies one process's effective security state: non-root
// uid (all of real/effective/saved/fs equal to the runner uid), no effective
// or bounding capabilities, and no_new_privs set.
func checkProcStatus(label string, st map[string]string) []string {
	var v []string
	uids := strings.Fields(st["Uid"])
	if len(uids) != 4 {
		v = append(v, fmt.Sprintf("%s: Uid line missing or malformed: %q", label, st["Uid"]))
	} else {
		for _, u := range uids {
			if u != runnerUID {
				v = append(v, fmt.Sprintf("%s: Uid %q, want all fields %s (non-root runner user)", label, st["Uid"], runnerUID))
				break
			}
		}
	}
	gids := strings.Fields(st["Gid"])
	if len(gids) == 0 {
		v = append(v, fmt.Sprintf("%s: Gid line missing", label))
	} else {
		for _, g := range gids {
			if g == "0" {
				v = append(v, fmt.Sprintf("%s: Gid %q includes root group", label, st["Gid"]))
				break
			}
		}
	}
	for _, key := range []string{"CapEff", "CapBnd"} {
		zero, err := capMaskZero(st[key])
		switch {
		case err != nil:
			v = append(v, fmt.Sprintf("%s: %s %v", label, key, err))
		case !zero:
			v = append(v, fmt.Sprintf("%s: %s=%s, want 0000000000000000", label, key, st[key]))
		}
	}
	if st["NoNewPrivs"] != "1" {
		v = append(v, fmt.Sprintf("%s: NoNewPrivs=%q, want 1", label, st["NoNewPrivs"]))
	}
	return v
}

// checkRunnerSecurity evaluates the runner container's inspect data and the
// /proc status of an exec'd process (self) and of the runner's PID 1. It
// returns every violation found.
func checkRunnerSecurity(insp container.InspectResponse, self, pid1 map[string]string) []string {
	var v []string
	if insp.ContainerJSONBase == nil || insp.HostConfig == nil {
		v = append(v, "inspect: HostConfig missing")
	} else {
		hc := insp.HostConfig
		if hc.Privileged {
			v = append(v, "inspect: HostConfig.Privileged=true")
		}
		if len(hc.CapAdd) != 0 {
			v = append(v, fmt.Sprintf("inspect: HostConfig.CapAdd=%v, want empty", []string(hc.CapAdd)))
		}
		dropAll := false
		for _, c := range hc.CapDrop {
			if strings.EqualFold(c, "ALL") {
				dropAll = true
			}
		}
		if !dropAll {
			v = append(v, fmt.Sprintf("inspect: HostConfig.CapDrop=%v, want ALL", []string(hc.CapDrop)))
		}
		nnp := false
		for _, o := range hc.SecurityOpt {
			if o == "no-new-privileges" || o == "no-new-privileges:true" || o == "no-new-privileges=true" {
				nnp = true
			}
		}
		if !nnp {
			v = append(v, fmt.Sprintf("inspect: HostConfig.SecurityOpt=%v, want no-new-privileges", hc.SecurityOpt))
		}
	}
	if insp.Config == nil {
		v = append(v, "inspect: Config missing")
	} else if insp.Config.User != runnerUser {
		v = append(v, fmt.Sprintf("inspect: Config.User=%q, want %q", insp.Config.User, runnerUser))
	}
	v = append(v, checkProcStatus("exec process", self)...)
	v = append(v, checkProcStatus("runner PID 1", pid1)...)
	return v
}
