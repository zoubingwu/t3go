package server

import (
	"fmt"
	"net"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var virtualInterface = regexp.MustCompile("^(docker|br-|veth|virbr|vmnet|vboxnet|vEthernet|podman|cni|flannel|cali|lxcbr|lxdbr|bridge[1-9][0-9]{2})")

func sharedIP(ip net.IP) bool {
	v := ip.To4()
	return v != nil && v[0] == 100 && v[1] >= 64 && v[1] <= 127
}
func privateIPv4(ip net.IP) bool {
	v := ip.To4()
	return v != nil && (ip.IsPrivate() || ip.IsLoopback() || sharedIP(ip) || v[0] == 0 || v[0] == 198 && (v[1] == 18 || v[1] == 19))
}
func virtualAdapter(dev net.Interface) bool {
	if virtualInterface.MatchString(dev.Name) {
		return true
	}
	if runtime.GOOS == "linux" {
		return strings.HasPrefix(dev.Name, "ve-") || strings.HasPrefix(dev.Name, "vb-") || strings.HasPrefix(dev.Name, "vz-")
	}
	mac := dev.HardwareAddr.String()
	return runtime.GOOS == "windows" && (strings.HasPrefix(mac, "0a:00:27:") || strings.HasPrefix(mac, "00:50:56:c0:00:"))
}
func advertisedHost(wildcard string, private bool) string {
	var cgnat, ipv6 string
	devices, _ := net.Interfaces()
	for _, dev := range devices {
		if dev.Flags&net.FlagLoopback != 0 || private && virtualAdapter(dev) {
			continue
		}
		addrs, _ := dev.Addrs()
		for _, a := range addrs {
			ip, _, err := net.ParseCIDR(a.String())
			if err != nil {
				continue
			}
			if ip.To4() != nil {
				if !private || privateIPv4(ip) && !sharedIP(ip) {
					return ip.String()
				}
				if sharedIP(ip) && cgnat == "" {
					cgnat = ip.String()
				}
			} else if ipv6 == "" && !private {
				ipv6 = ip.String()
			}
		}
	}
	if cgnat != "" {
		return cgnat
	}
	if ipv6 != "" {
		return ipv6
	}
	if wildcard == "::" {
		return "::1"
	}
	return "127.0.0.1"
}

type lanListener struct {
	net.Listener
	nextWarning time.Time
	suppressed  uint64
}

func (l *lanListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		local := c.LocalAddr().(*net.TCPAddr)
		remote := c.RemoteAddr().(*net.TCPAddr)
		if privateIPv4(local.IP) && privateIPv4(remote.IP) {
			return c, nil
		}
		c.Close()
		if now := time.Now(); !now.Before(l.nextWarning) {
			fmt.Fprintf(os.Stderr, "Closed non-private network connection (%s to %s, %d additional closed connections)\n", remote.IP, local.IP, l.suppressed)
			l.nextWarning = now.Add(time.Minute)
			l.suppressed = 0
		} else {
			l.suppressed++
		}
	}
}
