package serve

import (
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
)

func defaultHosts(addr string) []string {
	allowed := []string{"localhost", "127.0.0.1", "::1"}
	if name, err := os.Hostname(); err == nil && name != "" {
		allowed = append(allowed, name)
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return allowed
	}
	// The listener URL uses the canonical IP. A scoped URL may keep its
	// zone in Origin even when the HTTP client drops it from Host.
	literal, zone, scoped := strings.Cut(host, "%")
	ip := net.ParseIP(literal)
	if host != "" && !ip.IsUnspecified() {
		allowed = append(allowed, host)
		if ip == nil {
			return allowed
		}
		if scoped {
			allowed = append(allowed, literal)
		}
		if canonical := ip.String(); canonical != literal {
			allowed = append(allowed, canonical)
			if scoped {
				allowed = append(allowed, canonical+"%"+zone)
			}
		}
		return allowed
	}
	addrs, _ := net.InterfaceAddrs()
	for _, addr := range addrs {
		if network, ok := addr.(*net.IPNet); ok {
			allowed = append(allowed, network.IP.String())
		}
	}
	return allowed
}

// Browser origins are serialized as scheme and authority only.
func validOrigin(values []string, allowed []string) bool {
	if len(values) == 0 {
		return true
	}
	if len(values) != 1 || strings.ContainsAny(values[0], "?#") {
		return false
	}
	u, err := url.Parse(values[0])
	if err != nil || u.User != nil || u.Path != "" || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return false
		}
	}
	// Either side may use an absolute DNS name. Keep IPv6 literals intact.
	name := originName(strings.ToLower(u.Hostname()))
	return name != "" && slices.ContainsFunc(allowed, func(h string) bool {
		return originName(h) == name
	})
}

func originName(h string) string {
	if strings.Contains(h, ":") {
		return h
	}
	h = strings.TrimSuffix(h, ".")
	if strings.HasSuffix(h, ".") {
		return ""
	}
	return h
}
