package tools

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// WaitMode says where wait_for port and url may connect.
type WaitMode string

const (
	// WaitModeLocal is the default: this host only, loopback and the
	// addresses of its interfaces that are up. It cannot reach cloud
	// metadata or another machine, so a read-only server stays contained.
	WaitModeLocal WaitMode = "local"
	// WaitModeAllow is WaitModeLocal plus the destinations Config.WaitTargets
	// allows, for a server that must watch a few known hosts and nothing
	// else.
	WaitModeAllow WaitMode = "allow"
	// WaitModeBlock is the opposite: any destination but the ones
	// Config.WaitTargets lists, for a server that may reach out generally
	// while a few hosts (cloud metadata, a production database) stay
	// unreachable. The listed hosts must be written as IP addresses or
	// CIDRs: a refused name would still be looked up.
	WaitModeBlock WaitMode = "block"
	// WaitModeOpen allows any destination, whatever other flags say.
	WaitModeOpen WaitMode = "open"
)

// CheckWaitMode returns an error naming the accepted modes when mode is not
// one of them. The empty string is WaitModeLocal. CheckWaitRules is the
// startup check: it covers the targets for the mode as well.
func CheckWaitMode(mode WaitMode) error {
	_, err := parseWaitMode(mode)
	return err
}

// CanonicalWaitMode returns mode as parseWaitMode reads it (trimmed, ASCII
// lower case, empty as local), or mode as it is when it is not a mode. The
// worker handshake compares configurations, so both sides must spell a mode
// the same.
func CanonicalWaitMode(mode WaitMode) (WaitMode, error) {
	return parseWaitMode(mode)
}

// CheckWaitTargets returns an error for an entry that is not an IP address,
// a CIDR, a host name or "*", or is an address with an IPv6 zone, judged as
// in mode allow. CheckWaitRules also applies what the mode forbids.
func CheckWaitTargets(targets []string) error {
	_, err := newNetPolicy(WaitModeAllow, targets)
	return err
}

// CheckWaitRules checks mode and targets together, as gomcp does at startup:
// the mode must be one of the four, and in every mode but open, whose rules
// are unused, each entry must be valid. With block each entry must be an
// address or CIDR (not "*"), since a name's addresses are only learned by
// looking it up, which a blocked wait does anyway.
func CheckWaitRules(mode WaitMode, targets []string) error {
	_, err := newNetPolicy(mode, targets)
	return err
}

// parseWaitMode reads a mode, empty meaning WaitModeLocal, and says which
// modes Config.WaitTargets means anything in.
func parseWaitMode(mode WaitMode) (WaitMode, error) {
	switch m := WaitMode(strings.TrimSpace(lowerASCII(string(mode)))); m {
	case "":
		return WaitModeLocal, nil
	case WaitModeLocal, WaitModeAllow, WaitModeBlock, WaitModeOpen:
		return m, nil
	default:
		return "", fmt.Errorf("--wait-mode: %q is not local, allow, block or open", string(mode))
	}
}

// netPolicy decides where wait_for port and url may connect: this host
// (loopback and the addresses of its own interfaces that are up) and, in
// mode allow, the addresses and names Config.WaitTargets allows, or in mode
// block all but those. The check is made on each address actually dialed,
// after name lookup and on every redirect, so a name that resolves
// elsewhere (DNS rebinding) or a redirect cannot get around it.
type netPolicy struct {
	mode  WaitMode       // decides which of the fields below apply
	any   bool           // "*": any destination; in block, this host anyway
	nets  []netip.Prefix // IP addresses and CIDRs, IPv4 unmapped, without a zone
	names []string       // host names, ASCII lower case, allowed whatever they resolve to
	// local reports whether an address (unmapped, with its IPv6 zone if
	// any) is this host's own, lookup resolves a name and connect dials an
	// address with d. Tests replace them.
	local   func(netip.Addr) bool
	lookup  func(ctx context.Context, host string) ([]netip.Addr, error)
	connect func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error)
}

func newNetPolicy(mode WaitMode, targets []string) (*netPolicy, error) {
	m, err := parseWaitMode(mode)
	if err != nil {
		return nil, err
	}
	p := &netPolicy{mode: m, local: isLocalAddr, lookup: lookupAddrs, connect: dialWith}
	if m == WaitModeOpen {
		return p, nil // the rules are unused, and an invalid one must not fail startup
	}
	if m == WaitModeBlock {
		// The rule list is the whole point of the mode: "*" would refuse
		// every address, this host's own included, which local already
		// means better. A name would have to be resolved to learn what to
		// refuse.
		for _, h := range targets {
			h = strings.TrimSpace(h)
			switch {
			case h == "*":
				return nil, fmt.Errorf("--wait-mode=block: --wait-targets * refuses every destination; use --wait-mode local for this host only")
			case h != "" && !strings.Contains(h, "/"):
				if _, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")); err != nil && hostName(h) {
					return nil, fmt.Errorf("--wait-mode=block: %q is a host name, which needs a lookup to refuse: give its address or a CIDR", h)
				}
			}
		}
	}
	for _, h := range targets {
		h = strings.TrimSpace(h)
		switch {
		case h == "":
		case h == "*":
			p.any = true
		case strings.Contains(h, "/"):
			pfx, err := netip.ParsePrefix(h)
			if err != nil {
				return nil, badWaitTarget(h)
			}
			// Masking a shorter prefix loses the IPv4 mapping marker.
			if pfx.Addr().Is4In6() && pfx.Bits() < 96 {
				return nil, fmt.Errorf("--wait-targets: %q needs /96 or longer for IPv4-mapped IPv6. Use an IPv4 CIDR for IPv4 addresses", h)
			}
			p.nets = append(p.nets, unmapPrefix(pfx.Masked()))
		default:
			if ip, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")); err == nil {
				if ip.Zone() != "" {
					// A rule matches an address on every interface, so
					// fe80::1%eth0 would allow more than it says.
					return nil, fmt.Errorf("--wait-targets: %q has an IPv6 zone: write the address without it (it then matches on every interface)", h)
				}
				ip = plainAddr(ip)
				p.nets = append(p.nets, netip.PrefixFrom(ip, ip.BitLen()))
			} else if hostName(h) {
				if numericEnd(h) {
					return nil, fmt.Errorf("--wait-targets: %q looks like a mistyped IP address: a host name's last label cannot be all digits", h)
				}
				p.names = append(p.names, lowerASCII(h))
			} else {
				return nil, badWaitTarget(h)
			}
		}
	}
	return p, nil
}

func badWaitTarget(h string) error {
	return fmt.Errorf("--wait-targets: %q is not an IP address, a CIDR, a host name (without a port) or *", h)
}

// hostName reports whether s looks like a DNS name: dot-separated labels of
// letters, digits, - and _.
func hostName(s string) bool {
	s = strings.TrimSuffix(s, ".")
	if s == "" || len(s) > 253 {
		return false
	}
	for _, l := range strings.Split(s, ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}

// numericEnd reports whether the last label of host name s is all digits,
// which a host name's cannot be (RFC 1123), as in an IPv4 address that
// netip refuses: 192.168.1.300, 010.0.0.1 or 10.1.
func numericEnd(s string) bool {
	s = strings.TrimSuffix(s, ".")
	return strings.Trim(s[strings.LastIndex(s, ".")+1:], "0123456789") == ""
}

// lowerASCII turns the ASCII capitals of s to lower case and leaves every
// other byte as it is, as DNS compares names. Not strings.ToLower: it also
// turns other letters into ASCII ones (U+0130 'İ' into 'i', the Kelvin
// sign into 'k'), so another name would match.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// plainAddr drops an IPv6 zone and turns an IPv4-mapped IPv6 address
// (::ffff:192.0.2.1) into the IPv4 address it reaches.
func plainAddr(ip netip.Addr) netip.Addr { return ip.Unmap().WithZone("") }

// unmapPrefix turns an IPv4-mapped prefix (::ffff:192.0.2.0/120) into its
// IPv4 form (192.0.2.0/24), as addresses are compared unmapped.
func unmapPrefix(p netip.Prefix) netip.Prefix {
	if p.Addr().Is4In6() && p.Bits() >= 96 {
		return netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
	}
	return p
}

// isLocalAddr reports whether ip is this host (see localAddr).
func isLocalAddr(ip netip.Addr) bool { return localAddr(ip, hostAddrs) }

// localAddr reports whether ip is this host: a loopback address, an
// unspecified one (0.0.0.0 reaches the host itself) or the address of one
// of its interfaces that are up. ip is unmapped and may have an IPv6 zone
// (fe80::1%eth0), which names the interface a dial goes out on. A
// link-local address is only unique on its link: this host's fe80::1 on
// one interface can be another machine's on the next. So a zoned address
// is this host only if the interface its zone names is up and has it.
// Without a zone any interface that is up counts: Linux does not dial a
// link-local address without one, and Windows dials this host's own. own
// returns the addresses of the interface a zone names (none if it is
// down), or with "" those of all interfaces that are up (see hostAddrs).
func localAddr(ip netip.Addr, own func(zone string) ([]netip.Addr, error)) bool {
	zone, ip := ip.Zone(), ip.WithZone("")
	if zone == "" && (ip.IsLoopback() || ip.IsUnspecified()) {
		return true
	}
	addrs, err := own(zone)
	return err == nil && slices.Contains(addrs, ip)
}

// hostAddrs returns the plain addresses of this host's interfaces that are
// up, or with a zone those of the interface it names: by name, or else by
// index, as a dial reads a zone. A zone that names no interface is an
// error. An interface that is down has no addresses here: kube-proxy in
// IPVS mode puts every Service's virtual IP on kube-ipvs0, which it leaves
// down, and the kernel forwards connections to them to other machines.
func hostAddrs(zone string) ([]netip.Addr, error) {
	return upAddrs(zone, ifHooks{net.InterfaceAddrs, net.Interfaces, (*net.Interface).Addrs})
}

// ifHooks reads this host's interfaces: all the addresses, the interfaces
// and one interface's addresses. Tests replace them.
type ifHooks struct {
	all   func() ([]net.Addr, error)
	ifs   func() ([]net.Interface, error)
	addrs func(*net.Interface) ([]net.Addr, error)
}

// upAddrs is hostAddrs reading the interfaces with h.
func upAddrs(zone string, h ifHooks) ([]netip.Addr, error) {
	if zone != "" {
		list, err := h.ifs()
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(list, func(ifi net.Interface) bool { return ifi.Name == zone })
		if n, err := strconv.Atoi(zone); i < 0 && err == nil {
			i = slices.IndexFunc(list, func(ifi net.Interface) bool { return ifi.Index == n })
		}
		if i < 0 {
			return nil, fmt.Errorf("no interface %q", zone)
		}
		if list[i].Flags&net.FlagUp == 0 {
			return nil, nil
		}
		as, err := h.addrs(&list[i])
		return ipsOf(as), err
	}
	// All the addresses, less those of the interfaces that are down
	// (usually none), counted so that one also on an interface that is up
	// stays. Reading each interface that is up on its own would read every
	// address once per interface on Linux.
	as, err := h.all()
	if err != nil {
		return nil, err
	}
	list, err := h.ifs()
	if err != nil {
		return nil, err
	}
	ips := ipsOf(as)
	n := map[netip.Addr]int{}
	for _, ip := range ips {
		n[ip]++
	}
	for i := range list {
		if list[i].Flags&net.FlagUp != 0 {
			continue
		}
		down, err := h.addrs(&list[i])
		if err != nil {
			return nil, err
		}
		for _, ip := range ipsOf(down) {
			n[ip]--
		}
	}
	var out []netip.Addr
	for _, ip := range ips {
		if n[ip] > 0 {
			out = append(out, ip)
			n[ip] = 0 // once
		}
	}
	return out, nil
}

// ipsOf returns the plain addresses of as.
func ipsOf(as []net.Addr) []netip.Addr {
	var out []netip.Addr
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok {
				out = append(out, plainAddr(ip))
			}
		}
	}
	return out
}

func lookupAddrs(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func dialWith(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
	return d.DialContext(ctx, network, addr)
}

// allowedIP reports whether the policy allows ip.
func (p *netPolicy) allowedIP(ip netip.Addr) bool {
	if p.mode == WaitModeOpen || p.any && p.mode == WaitModeAllow {
		return true
	}
	if p.mode == WaitModeBlock {
		// Block is the opposite of local: an address nothing refuses is
		// reachable wherever it is, this host or another machine.
		return !p.blocked(ip)
	}
	// A rule matches an address whatever its zone. local gets the zone: it
	// names the interface whose address this must be.
	if p.mode == WaitModeAllow && slices.ContainsFunc(p.nets, func(n netip.Prefix) bool {
		return n.Contains(plainAddr(ip))
	}) {
		return true
	}
	return p.local(ip.Unmap())
}

// blocked reports whether a block rule refuses ip. It is separate from
// allowedIP because a name has several addresses: see dial.
func (p *netPolicy) blocked(ip netip.Addr) bool {
	if p.mode != WaitModeBlock {
		return false
	}
	plain := plainAddr(ip)
	return slices.ContainsFunc(p.nets, func(n netip.Prefix) bool { return n.Contains(plain) })
}

// openWorld reports whether the policy allows a destination that is not
// this host.
func (p *netPolicy) openWorld() bool {
	if p.mode == WaitModeOpen || p.mode == WaitModeBlock {
		return true
	}
	if p.mode == WaitModeLocal {
		return false // the rules are parsed but unused
	}
	if p.any {
		return true // "*" reaches every address
	}
	for _, n := range p.names {
		if n != "localhost" {
			return true
		}
	}
	for _, n := range p.nets {
		a := n.Addr()
		loopback := a.IsLoopback() && (a.Is4() && n.Bits() >= 8 || a.Is6() && n.Bits() == 128)
		// A rule for an IPv6 link-local address matches it on every link,
		// so it reaches other machines even if the address is also ours.
		own := n.IsSingleIP() && !(a.Is6() && a.IsLinkLocalUnicast()) && p.local(a)
		if !loopback && !own {
			return true
		}
	}
	return false
}

// rulesOf returns the policy's rules for a message: an address as itself, a
// CIDR as written, and a name as it is.
func (p *netPolicy) rulesOf() []string {
	var out []string
	if p.any {
		out = append(out, "*")
	}
	for _, n := range p.nets {
		if n.IsSingleIP() {
			out = append(out, n.Addr().String())
		} else {
			out = append(out, n.String())
		}
	}
	return append(out, p.names...)
}

// reach tells the model where port and url may connect.
func (p *netPolicy) reach() string {
	switch {
	case p.mode == WaitModeOpen || p.mode == WaitModeAllow && p.any:
		return "port and url may connect to any host."
	case p.mode == WaitModeLocal && (p.any || len(p.nets)+len(p.names) > 0):
		// Rules set without the mode are the common upgrade: say they are
		// not used, rather than let them look obeyed.
		return "port and url connect only to this host (localhost and its own addresses); " +
			"targets are set but unused until --wait-mode is allow, and any other destination " +
			"is refused at once."
	case p.mode == WaitModeBlock:
		return "port and url may connect to any host except " + strings.Join(p.rulesOf(), ", ") +
			", which win even over this host's own addresses; any other destination is fine."
	}
	s := "port and url connect only to this host (localhost and its own addresses)"
	if more := p.rulesOf(); len(more) > 0 {
		s += " and to " + strings.Join(more, ", ")
	}
	return s + "; any other destination is refused at once."
}

// blockedError is a destination the policy does not allow.
type blockedError struct {
	name     string     // the host name asked for, if any
	ip       netip.Addr // else the address
	redirect bool       // a redirect's target, which the server chose: not named
	mode     WaitMode   // the policy's mode, which shapes the advice
	// byAddr is a name refused because one of its addresses is, not
	// because the name is (in block, where the address is what is listed).
	byAddr bool
}

func (e *blockedError) Error() string {
	// A name's addresses are not shown: they would tell what internal
	// names resolve to. Nor is an address's zone, which can be any text.
	dest := e.name
	if dest == "" {
		dest = e.ip.WithZone("").String()
	}
	msg := dest + " is not an allowed destination"
	if e.redirect {
		msg = "redirected to a destination that is not allowed"
	}
	if e.mode == WaitModeBlock && e.byAddr {
		// A name, refused for one address: the name itself is not listed.
		return msg + ": wait_for port and url may connect to any host but the ones --wait-targets " +
			"lists, and one of the addresses the name has is listed; take that one out to reach it"
	}
	switch e.mode {
	case WaitModeOpen:
		return msg + ": wait_for port and url may connect to any host"
	case WaitModeBlock:
		return msg + ": wait_for port and url may connect to any host but the ones --wait-targets " +
			"lists, so this one is listed there; take it out to reach it"
	default:
		return msg + ": wait_for port and url connect only to this host " +
			"(loopback and its own addresses) and to what the operator allows with --wait-targets; " +
			"to reach it, the operator can add it to --wait-targets (GOMCP_WAIT_TARGETS) and run with " +
			"--wait-mode allow, or turn the rules off with --wait-mode open"
	}
}

// asBlocked returns the *blockedError in err's chain, or nil.
func asBlocked(err error) error {
	var b *blockedError
	if errors.As(err, &b) {
		return b
	}
	return nil
}

// dial connects to addr (host:port) within timeout, name lookup included,
// but only to allowed addresses. A name is resolved here and each of its
// addresses checked: in allow those not allowed are skipped, and with none
// left the error is a *blockedError, without a connection attempt. In block
// a single refused address refuses the whole name (see below). A name
// allowed by name, and anything under "*", may connect to whatever it
// resolves to.
func (p *netPolicy) dial(ctx context.Context, network, addr string, timeout time.Duration) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	name := ""
	ips := []netip.Addr{}
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = append(ips, ip)
	} else {
		name = host
		if ips, err = p.lookup(ctx, host); err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
	}
	// A name is trusted only as a rule writes it, but for the case of ASCII
	// letters: the name looked up is the name allowed. With a trailing dot
	// it is another DNS name (looked up without the search domains), and a
	// name with other than ASCII characters never matches.
	//
	// Both a name rule and "*" are rules of the allow mode only. In local
	// they are parsed but unused, and trusting them would widen the policy
	// the description promises; in block neither can be one, since only
	// addresses are compared.
	trusted := p.mode == WaitModeAllow &&
		(p.any || name != "" && slices.Contains(p.names, lowerASCII(name)))
	var allowed []netip.Addr
	refused := false
	for _, ip := range ips {
		// In block every address of a name must pass: one blocked address
		// can be the one that answers, as a cloud metadata address does.
		if p.blocked(ip) {
			refused = true
			continue
		}
		if trusted || p.allowedIP(ip) {
			allowed = append(allowed, ip.Unmap())
		}
	}
	if refused {
		return nil, &blockedError{name: name, ip: ips[0], mode: p.mode, byAddr: name != ""}
	}
	if len(allowed) == 0 {
		return nil, &blockedError{name: name, ip: ips[0], mode: p.mode}
	}
	d := net.Dialer{}
	if !trusted {
		// Checked again on the address the socket connects to.
		d.Control = p.control
	}
	var first error
	for i, ip := range allowed {
		// Each address gets a share of the time left, so one that does not
		// answer leaves time for the next.
		actx, cancel := dialShare(ctx, len(allowed)-i)
		c, err := p.connect(actx, &d, network, net.JoinHostPort(ip.String(), port))
		cancel()
		if err == nil {
			return c, nil
		}
		if first == nil {
			first = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, first
}

// minDialShare is the least time an address gets when there are several
// to try. It is below net.Dialer's 2s, as a port check has 2s in all.
const minDialShare = 500 * time.Millisecond

// dialShare returns ctx with a deadline for the next of n addresses left
// to try: an equal share of the time left, at least minDialShare (or all
// that is left). The last address gets all that is left.
func dialShare(ctx context.Context, n int) (context.Context, context.CancelFunc) {
	end, ok := ctx.Deadline()
	if !ok || n <= 1 {
		return context.WithCancel(ctx)
	}
	left := time.Until(end)
	share := left / time.Duration(n)
	if share < minDialShare {
		share = min(minDialShare, left)
	}
	return context.WithTimeout(ctx, share)
}

func (p *netPolicy) control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return &blockedError{name: address, mode: p.mode}
	}
	if !p.allowedIP(ap.Addr()) {
		return &blockedError{ip: ap.Addr(), mode: p.mode}
	}
	return nil
}

var (
	errTooManyRedirects = errors.New("stopped after 10 redirects")
	errRedirectScheme   = errors.New("redirected to a URL that is not http or https")
)

// netFailure names the kind of a failed connection or request, such as
// "connection refused" or "timed out", or returns other. The error's own
// text is not used: it can quote what the other side sent (the first line
// of a service that does not speak HTTP, the names in a TLS certificate).
func netFailure(err error, other string) string {
	var (
		dnsErr    *net.DNSError
		verify    *tls.CertificateVerificationError
		unknownCA x509.UnknownAuthorityError
		badName   x509.HostnameError
		badCert   x509.CertificateInvalidError
		record    tls.RecordHeaderError
		alert     tls.AlertError
		ne        net.Error
		errno     syscall.Errno
		op        *net.OpError
	)
	switch {
	case errors.Is(err, errTooManyRedirects):
		return errTooManyRedirects.Error()
	case errors.Is(err, errRedirectScheme):
		return errRedirectScheme.Error()
	case errors.As(err, &dnsErr):
		switch {
		case dnsErr.IsNotFound:
			return "DNS lookup failed: no such host"
		case dnsErr.IsTimeout:
			return "DNS lookup timed out"
		}
		return "DNS lookup failed"
	case connRefused(err):
		return "connection refused"
	case errors.As(err, &verify), errors.As(err, &unknownCA), errors.As(err, &badName), errors.As(err, &badCert):
		return "TLS certificate not trusted (insecure accepts any)"
	case errors.Is(err, http.ErrSchemeMismatch):
		return "TLS handshake failed: the server answered plain HTTP"
	case errors.As(err, &record):
		return "TLS handshake failed: not a TLS server"
	case errors.As(err, &alert):
		return "TLS handshake failed"
	case errors.As(err, &ne) && ne.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed without a response"
	case errors.As(err, &errno):
		// A local system error such as "no route to host".
		if errors.As(err, &op) && op.Op == "dial" {
			return "connect failed: " + errno.Error()
		}
		return "connection lost: " + errno.Error()
	}
	inner := err
	for u := errors.Unwrap(inner); u != nil; u = errors.Unwrap(inner) {
		inner = u
	}
	if strings.HasPrefix(inner.Error(), "tls: ") {
		return "TLS handshake failed"
	}
	return other
}
