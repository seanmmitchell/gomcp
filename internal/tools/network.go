package tools

import (
	"context"
	"fmt"
	"net"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type networkIn struct {
	toolJobOptions
	Sockets string `json:"sockets,omitempty" jsonschema:"which sockets to list: listening (default), all (with established connections) or none"`
}

func (r *registry) addNetwork() {
	addJobTool(r, &mcp.Tool{
		Name:  "network_info",
		Title: "Network configuration",
		Description: "Network view of this host: interfaces with their addresses, MAC and MTU, routes, DNS " +
			"resolvers, and listening sockets with their processes (ss), or all connections.",
	}, false, r.networkInfo)
}

func (r *registry) networkInfo(ctx context.Context, in networkIn) (string, error) {
	sockets := in.Sockets
	if sockets == "" {
		sockets = "listening"
	}
	if sockets != "listening" && sockets != "all" && sockets != "none" {
		return "", fmt.Errorf("sockets must be listening, all or none, not %q", in.Sockets)
	}
	var b strings.Builder
	host, _ := os.Hostname()
	fmt.Fprintf(&b, "hostname: %s\n", host)

	b.WriteString("\n== interfaces ==\n")
	ifaces, err := net.Interfaces()
	if err != nil {
		fmt.Fprintf(&b, "(unavailable: %v)\n", err)
	}
	for _, i := range ifaces {
		state := "down"
		if i.Flags&net.FlagUp != 0 {
			state = "up"
		}
		line := fmt.Sprintf("%s: %s mtu %d", i.Name, state, i.MTU)
		if len(i.HardwareAddr) > 0 {
			line += " mac " + i.HardwareAddr.String()
		}
		b.WriteString(line + "\n")
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			fmt.Fprintf(&b, "    %s\n", a.String())
		}
	}

	o := runOpts{Timeout: 15 * time.Second, Max: r.cfg.MaxOutput / 2}
	section := func(title string, cmds ...[]string) string {
		var diagnostic string
		for _, c := range cmds {
			if !have(c[0]) {
				continue
			}
			out, err := output(ctx, o, c[0], c[1:]...)
			if err != nil {
				diagnostic = fmt.Sprintf("%s failed: %v", strings.Join(c, " "), err)
				continue
			}
			if strings.TrimSpace(out) == "" {
				if diagnostic == "" {
					diagnostic = strings.Join(c, " ") + " returned no output"
				}
				continue
			}
			fmt.Fprintf(&b, "\n== %s (%s) ==\n%s\n", title, strings.Join(c, " "), strings.TrimRight(out, "\n"))
			return ""
		}
		return diagnostic
	}
	switch runtime.GOOS {
	case "linux":
		section("routes", []string{"ip", "route", "show"}, []string{"route", "-n"}, []string{"netstat", "-rn"})
		section("ipv6 routes", []string{"ip", "-6", "route", "show"})
	case "windows":
		section("routes", []string{"route", "print"})
	default:
		section("routes", []string{"netstat", "-rn"})
	}

	if conf, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		var lines []string
		stub := false
		for _, l := range strings.Split(string(conf), "\n") {
			f := strings.Fields(l)
			if len(f) > 1 && (f[0] == "nameserver" || f[0] == "search" || f[0] == "domain") {
				lines = append(lines, l)
				stub = stub || f[1] == "127.0.0.53"
			}
		}
		fmt.Fprintf(&b, "\n== dns (/etc/resolv.conf) ==\n%s\n", strings.Join(lines, "\n"))
		if stub {
			section("dns upstream", []string{"resolvectl", "dns"})
		}
	}

	if sockets != "none" {
		o.Sudo = r.sudo() // process names of other users' sockets need root
		var cmds [][]string
		if sockets == "listening" {
			cmds = [][]string{{"ss", "-tulnp"}, {"netstat", "-tulnp"}, {"netstat", "-an"}}
		} else {
			cmds = [][]string{{"ss", "-tunap"}, {"netstat", "-tunap"}, {"netstat", "-an"}}
		}
		before := b.Len()
		diagnostic := section(sockets+" sockets", cmds...)
		if b.Len() == before {
			if diagnostic == "" {
				diagnostic = "neither ss nor netstat is available"
			}
			fmt.Fprintf(&b, "\n== sockets ==\n(%s)\n", diagnostic)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
