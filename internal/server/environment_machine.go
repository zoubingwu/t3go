package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

func hostProbe(path string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func hostLabel(cwd string) string {
	if label := strings.TrimSpace(os.Getenv("T3CODE_ENVIRONMENT_LABEL")); label != "" {
		return label
	}
	switch runtime.GOOS {
	case "darwin":
		if label := hostProbe("/usr/sbin/scutil", "--get", "ComputerName"); label != "" {
			return label
		}
	case "linux":
		contents, _ := os.ReadFile("/etc/machine-info")
		for line := range strings.SplitSeq(string(contents), "\n") {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "PRETTY_HOSTNAME="); ok {
				value = strings.TrimSpace(value)
				if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[0] == value[len(value)-1] {
					value = strings.TrimSpace(value[1 : len(value)-1])
				}
				if value != "" {
					return value
				}
				break
			}
		}
		if label := hostProbe("hostnamectl", "--pretty"); label != "" {
			return label
		}
	}
	if hostname, _ := os.Hostname(); strings.TrimSpace(hostname) != "" {
		label := strings.TrimSpace(hostname)
		if runtime.GOOS == "linux" {
			kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
			if strings.Contains(strings.ToLower(string(kernel)), "microsoft") {
				label += " WSL"
				if distro := strings.TrimSpace(os.Getenv("WSL_DISTRO_NAME")); distro != "" {
					label += " (" + distro + ")"
				}
			}
		}
		return label
	}
	if name := filepath.Base(cwd); name != "." && name != "" && name != string(filepath.Separator) {
		return name
	}
	return "T3 environment"
}

func appleMachine(name string) string {
	name = strings.ToLower(strings.Join(strings.Fields(name), ""))
	switch {
	case strings.HasPrefix(name, "macmini"):
		return "mac-mini"
	case strings.HasPrefix(name, "macstudio"):
		return "mac-studio"
	case strings.HasPrefix(name, "macbook"):
		return "laptop"
	case strings.HasPrefix(name, "imac"), strings.HasPrefix(name, "macpro"):
		return "desktop"
	}
	return ""
}

var environmentMachine = sync.OnceValue(func() string {
	if kind := os.Getenv("T3CODE_ENVIRONMENT_MACHINE_KIND"); slices.Contains([]string{"server", "cloud", "linux", "desktop", "laptop", "mac-mini", "mac-studio"}, kind) {
		return kind
	}
	switch runtime.GOOS {
	case "darwin":
		info := hostProbe("/usr/sbin/ioreg", "-rd1", "-n", "product")
		match := regexp.MustCompile(`"product-name"\s*=\s*<"([^"]+)">`).FindStringSubmatch(info)
		if len(match) == 2 {
			if kind := appleMachine(match[1]); kind != "" {
				return kind
			}
		}
		return appleMachine(hostProbe("/usr/sbin/sysctl", "-n", "hw.model"))
	case "linux":
		read := func(path string) string { b, _ := os.ReadFile(path); return strings.TrimSpace(string(b)) }
		if strings.Contains(strings.ToLower(read("/proc/sys/kernel/osrelease")), "microsoft") {
			return "linux"
		}
		product := read("/sys/class/dmi/id/product_name")
		vendor := strings.ToLower(read("/sys/class/dmi/id/sys_vendor") + " " + product)
		for _, mark := range []string{"qemu", "kvm", "bochs", "vmware", "virtualbox", "innotek", "xen", "parallels", "amazon ec2", "google compute engine", "digitalocean", "hetzner", "linode", "vultr", "scaleway", "openstack", "cloud", "virtual machine"} {
			if strings.Contains(vendor, mark) {
				return "cloud"
			}
		}
		if kind := appleMachine(product); kind != "" {
			return kind
		}
		switch read("/sys/class/dmi/id/chassis_type") {
		case "3", "4", "5", "6", "7", "13", "15", "16", "35":
			return "desktop"
		case "8", "9", "10", "14", "31", "32":
			return "laptop"
		case "17", "18", "19", "20", "21", "22", "23", "24", "28":
			return "server"
		}
	}
	return ""
})
