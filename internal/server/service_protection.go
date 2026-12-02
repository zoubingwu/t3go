package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

func printServiceProtection(ctx context.Context, unitDir string) {
	props, ok := serviceProbe(ctx, "systemctl", "--user", "show", "t3code.service", "--property=ControlGroup,MainPID")
	if !ok {
		return
	}
	var cgroup string
	var pid int
	for line := range strings.SplitSeq(props, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "ControlGroup":
			cgroup = strings.Trim(value, "/")
		case "MainPID":
			pid, _ = strconv.Atoi(value)
		}
	}
	if !filepath.IsLocal(cgroup) || cgroup == "." {
		return
	}
	const root = "/sys/fs/cgroup"
	controllers, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	protection := "on"
	if err == nil && !slices.Contains(strings.Fields(string(controllers)), "memory") {
		protection = "unavailable, the kernel's memory cgroup controller is disabled. Add `cgroup_enable=memory` to the kernel command line and reboot."
	} else {
		if _, err := os.Stat(filepath.Join(unitDir, "t3code.service.d", "90-t3code-protect.conf")); err == nil {
			protection += " (t3go service protect)"
		}
		path := root
		for part := range strings.SplitSeq(cgroup, "/") {
			path = filepath.Join(path, part)
			low, min := serviceFileText(filepath.Join(path, "memory.low")), serviceFileText(filepath.Join(path, "memory.min"))
			if (low == "" || low == "0") && (min == "" || min == "0") {
				protection = "off, " + part + " grants none. Run `t3go service protect`."
				break
			}
		}
	}
	fmt.Println("  Memory protection:", protection)
	if pid > 0 {
		if score := serviceFileText(filepath.Join("/proc", strconv.Itoa(pid), "oom_score_adj")); score != "" {
			fmt.Println("  OOM score:", score)
		}
	}
}
