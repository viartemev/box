package sandbox

import (
	"fmt"
	"strconv"
	"strings"
)

// Port forwards a host port to a port in the VM: the agent runs a service, the
// developer opens it in a browser.
type Port struct {
	Host  int
	Guest int
}

func (p Port) String() string { return fmt.Sprintf("%d:%d", p.Host, p.Guest) }

// ParsePort reads HOST[:GUEST]. The bind address is not accepted: box always
// binds the host side to loopback, so the service is not exposed to the network.
func ParsePort(s string) (Port, error) {
	host, guest, found := strings.Cut(s, ":")
	if !found {
		guest = host
	}
	h, err1 := portNumber(host)
	g, err2 := portNumber(guest)
	if err1 != nil || err2 != nil {
		return Port{}, fmt.Errorf("порт %q: нужно ПОРТ или ПОРТ_ХОСТА:ПОРТ_В_VM, например 8080 или 8080:80 (слушает всегда 127.0.0.1)", s)
	}
	return Port{Host: h, Guest: g}, nil
}

func portNumber(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("неверный порт %q", s)
	}
	return n, nil
}

// portArgs publishes the ports on 127.0.0.1 only. msb also binds there by
// default, but a default can change; 0.0.0.0 would open the agent's service
// to the local network. --no-net denies ingress as well as egress, so each port
// gets an ingress rule for host loopback and that guest port alone; egress
// rules are untouched (checked with msb 0.7.14: the VM still cannot reach the host).
func portArgs(ports []Port) []string {
	var args []string
	for _, p := range ports {
		args = append(args,
			"-p", fmt.Sprintf("127.0.0.1:%d:%d", p.Host, p.Guest),
			"--net-rule", fmt.Sprintf("allow:ingress@127.0.0.1:tcp:%d", p.Guest))
	}
	return args
}
