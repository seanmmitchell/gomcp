package tools

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// testNames stands in for DNS in the policy tests, which looks names up
// as they are, but for the case of ASCII letters.
var testNames = map[string]string{
	"app.example.com":      "127.0.0.1",
	"app.example.com.":     "127.0.0.1",
	"other.example.com":    "127.0.0.1",
	"metadata.example.com": "169.254.169.254",
	"mixed.example.com":    "169.254.169.254,127.0.0.1",
	"dual.example.com":     "192.0.2.10,127.0.0.1",
	"wiki.example.com":     "127.0.0.1",
	"wiki_1.example.com":   "127.0.0.1",
	// Names that only Unicode case mapping makes allowed ones (U+0130 'İ'
	// into 'i', the Kelvin sign into 'k'), and the IDNA form net/http
	// looks one up as. Each is another name, whoever owns it.
	"w\u0130ki.example.com":    "127.0.0.1",
	"wi\u212Ai.example.com":    "127.0.0.1",
	"w\u0130ki_1.example.com":  "127.0.0.1",
	"wi\u212Ai_1.example.com":  "127.0.0.1",
	"xn--wiki-rwc.example.com": "127.0.0.1",
}

// blackhole stands for addresses that do not answer in the policy tests.
var blackhole = netip.MustParsePrefix("192.0.2.0/24")

// testPolicy is the policy for hosts, resolving names with testNames. With
// remote, nothing counts as this host, so a test server on 127.0.0.1
// stands in for a remote destination and only the rules decide. Its
// connections never leave this host, even if the policy lets through what
// it should not: loopback is dialed, an address in blackhole does not
// answer, and dialing any other address fails the test.
func testPolicy(t *testing.T, hosts []string, remote bool) *netPolicy {
	t.Helper()
	return testPolicyMode(t, WaitModeAllow, hosts, remote)
}

// testPolicyMode is testPolicy with a mode.
func testPolicyMode(t *testing.T, mode WaitMode, hosts []string, remote bool) *netPolicy {
	t.Helper()
	p, err := newNetPolicy(mode, hosts)
	if err != nil {
		t.Fatal(err)
	}
	if remote {
		p.local = func(netip.Addr) bool { return false }
	}
	p.lookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		a, ok := testNames[lowerASCII(host)]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		var out []netip.Addr
		for _, s := range strings.Split(a, ",") {
			out = append(out, netip.MustParseAddr(s))
		}
		return out, nil
	}
	// A remote destination the policy let through is only proved reachable,
	// not really connected, which the policy tests want. Tests of the dial
	// itself use testDial, which fails on an address the policy skipped.
	p.connect = func(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
		ap, err := netip.ParseAddrPort(addr)
		switch {
		case err != nil:
			t.Errorf("dial %q: not an address", addr)
		case ap.Addr().Unmap().IsLoopback():
			return d.DialContext(ctx, network, addr)
		case blackhole.Contains(ap.Addr().Unmap()):
			<-ctx.Done()
			return nil, &net.OpError{Op: "dial", Net: network, Err: ctx.Err()}
		}
		// Another address: report it as reached.
		return nil, errReached
	}
	return p
}

// errReached marks a remote address the stub dial reached: not a blocked
// destination, so the policy let it through.
var errReached = errors.New("reached in test")

// ownAddr returns a non-loopback IPv4 address of an interface of this host
// that is up, if it has one.
func ownAddr(t *testing.T) netip.Addr {
	addrs, _ := hostAddrs("")
	for _, ip := range addrs {
		if ip.Is4() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
			return ip
		}
	}
	t.Skip("no non-loopback IPv4 address")
	return netip.Addr{}
}

func TestWaitTargetsParse(t *testing.T) {
	for _, h := range []string{"192.0.2.10", "192.0.2.0/24", "2001:db8::/32", "[2001:db8::1]", "::ffff:198.51.100.0/120",
		"db.example.com", "DB.Example.com.", "*", " web_1.example.com ", "localhost", "10.example.com", "web1", "node-01.example1", ""} {
		if err := CheckWaitTargets([]string{h}); err != nil {
			t.Errorf("%q: %v", h, err)
		}
	}
	for _, h := range []string{"db.example.com:5432", "192.0.2.0/33", "*.example.com", "http://example.com", "-db.example.com", "a..b", "a b", "fe80::%eth0/10"} {
		if err := CheckWaitTargets([]string{"192.0.2.1", h}); err == nil || !strings.Contains(err.Error(), "--wait-targets") {
			t.Errorf("%q: accepted (%v)", h, err)
		}
	}
	// A rule matches an address on every interface, so one with a zone
	// would allow more than it says: refused, naming the zone.
	for _, h := range []string{"fe80::1%eth0", "[fe80::1%2]", "::ffff:192.0.2.1%eth0"} {
		if err := CheckWaitTargets([]string{h}); err == nil || !strings.Contains(err.Error(), "--wait-targets") || !strings.Contains(err.Error(), "zone") {
			t.Errorf("%q: %v, want refused for its zone", h, err)
		}
	}
	// A host name's last label cannot be all digits, so these are IPv4
	// addresses netip refuses, not names to trust whatever they resolve to.
	for _, h := range []string{"192.168.1.300", "010.0.0.1", "10.0.0.010", "10.1", "10.1.", "2130706433", "0x7f.1"} {
		if err := CheckWaitTargets([]string{h}); err == nil || !strings.Contains(err.Error(), "--wait-targets") || !strings.Contains(err.Error(), "mistyped IP address") {
			t.Errorf("%q: %v, want refused as a mistyped IP address", h, err)
		}
	}
}

// TestWaitModeParse: the mode is read apart from case and space, empty is
// local, and anything else is refused naming the modes.
func TestWaitModeParse(t *testing.T) {
	for _, c := range []struct {
		in   WaitMode
		want WaitMode
	}{{"", WaitModeLocal}, {" ", WaitModeLocal}, {"local", WaitModeLocal}, {"LOCAL", WaitModeLocal},
		{"Allow", WaitModeAllow}, {" block ", WaitModeBlock}, {"open", WaitModeOpen}} {
		p, err := newNetPolicy(c.in, nil)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if p.mode != c.want {
			t.Errorf("%q: mode %q, want %q", c.in, p.mode, c.want)
		}
	}
	for _, m := range []WaitMode{"any", "deny", "allowlist", "Local,allow"} {
		err := CheckWaitMode(m)
		if err == nil || !strings.Contains(err.Error(), "--wait-mode") || !strings.Contains(err.Error(), "open") {
			t.Errorf("%q: %v, want refused naming the modes", m, err)
		}
	}
	// The rules of an open policy are unused, so even invalid ones pass.
	if _, err := newNetPolicy(WaitModeOpen, []string{"a b", "db.example.com:1"}); err != nil {
		t.Errorf("open with bad rules: %v", err)
	}
	// In block, "*" would refuse this host too, and a name would have to be
	// resolved to know what to refuse.
	if err := CheckWaitRules(WaitModeBlock, []string{"*"}); err == nil || !strings.Contains(err.Error(), "local") {
		t.Errorf("block with *: %v, want refused", err)
	}
	for _, h := range []string{"db.example.com", "localhost", "10.1"} {
		if err := CheckWaitRules(WaitModeBlock, []string{h}); err == nil || !strings.Contains(err.Error(), "host name") {
			t.Errorf("block with %q: %v, want refused as a name", h, err)
		}
	}
	for _, h := range []string{"192.0.2.10", "192.0.2.0/24", "2001:db8::/32", "[2001:db8::1]", ""} {
		if err := CheckWaitRules(WaitModeBlock, []string{h}); err != nil {
			t.Errorf("block with %q: %v", h, err)
		}
	}
}

// TestNetPolicyAllowedIP: this host is always allowed, and the rules decide
// the rest: they allow in allow, and refuse in block.
func TestNetPolicyAllowedIP(t *testing.T) {
	for _, c := range []struct {
		hosts []string
		ip    string
		want  bool
	}{
		{nil, "127.0.0.1", true},
		{nil, "127.8.9.10", true},
		{nil, "::1", true},
		{nil, "::ffff:127.0.0.1", true},
		{nil, "0.0.0.0", true},
		{nil, "169.254.169.254", false},
		{nil, "::ffff:169.254.169.254", false},
		{nil, "fd00:ec2::254", false},
		{nil, "192.0.2.10", false},
		{[]string{"192.0.2.0/24"}, "192.0.2.10", true},
		{[]string{"192.0.2.0/24"}, "::ffff:192.0.2.10", true},
		{[]string{"192.0.2.0/24"}, "192.0.3.10", false},
		{[]string{"198.51.100.7"}, "198.51.100.7", true},
		{[]string{"198.51.100.7"}, "198.51.100.8", false},
		{[]string{"::ffff:198.51.100.0/120"}, "198.51.100.200", true},
		{[]string{"2001:db8::/32"}, "2001:db8::5", true},
		{[]string{"2001:db8::/32"}, "2001:db9::5", false},
		{[]string{"[2001:db8::1]"}, "2001:db8::1", true},
		{[]string{"*"}, "169.254.169.254", true},
		{[]string{"metadata.example.com"}, "169.254.169.254", false}, // a name allows the name, not an address
	} {
		p, err := newNetPolicy(WaitModeAllow, c.hosts)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.allowedIP(netip.MustParseAddr(c.ip)); got != c.want {
			t.Errorf("%v: allowedIP(%s) = %v, want %v", c.hosts, c.ip, got, c.want)
		}
	}
	// This host's own addresses are allowed by default.
	own := ownAddr(t)
	if p, _ := newNetPolicy(WaitModeAllow, nil); !p.allowedIP(own) {
		t.Errorf("own address %s is not allowed", own)
	}
}

func TestNetPolicyOpenWorld(t *testing.T) {
	for _, c := range []struct {
		hosts []string
		want  bool
	}{
		{nil, false},
		{[]string{"127.0.0.0/8", "::1", "localhost"}, false},
		{[]string{"127.0.0.0/7"}, true},
		{[]string{"192.0.2.0/24"}, true},
		{[]string{"db.example.com"}, true},
		{[]string{"*"}, true},
		{[]string{"0.0.0.0/0"}, true},
	} {
		p, err := newNetPolicy(WaitModeAllow, c.hosts)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.openWorld(); got != c.want {
			t.Errorf("%v: openWorld = %v, want %v", c.hosts, got, c.want)
		}
	}
}

// TestWaitForAnnotations: wait_for is read-only, and open world only where
// the mode lets it reach more than this host.
func TestWaitForAnnotations(t *testing.T) {
	for _, c := range []struct {
		mode  WaitMode
		hosts []string
		open  bool
		desc  string
	}{
		{WaitModeLocal, nil, false, "connect only to this host"},
		{WaitModeLocal, []string{"192.0.2.0/24"}, false, "connect only to this host"},
		{WaitModeAllow, []string{"127.0.0.0/8"}, false, "and to 127.0.0.0/8"},
		{WaitModeAllow, []string{"192.0.2.0/24", "db.example.com"}, true, "and to 192.0.2.0/24, db.example.com"},
		{WaitModeAllow, []string{"198.51.100.7"}, true, "and to 198.51.100.7;"},
		{WaitModeAllow, []string{"*"}, true, "may connect to any host"},
		{WaitModeBlock, []string{"169.254.169.254"}, true, "any host except 169.254.169.254"},
		{WaitModeBlock, []string{"169.254.169.254", "fd00:ec2::254/128"}, true, "which win even over this host's own addresses"},
		{WaitModeOpen, nil, true, "may connect to any host"},
	} {
		res, err := connect(t, Config{WaitMode: c.mode, WaitTargets: c.hosts}).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var tool *mcp.Tool
		for _, x := range res.Tools {
			if x.Name == "wait_for" {
				tool = x
			}
		}
		if tool == nil || tool.Annotations == nil {
			t.Fatalf("%s %v: wait_for or its annotations missing", c.mode, c.hosts)
		}
		a := tool.Annotations
		if !a.ReadOnlyHint || a.OpenWorldHint == nil || *a.OpenWorldHint != c.open {
			t.Errorf("%s %v: annotations %+v, want read-only and open world %v", c.mode, c.hosts, a, c.open)
		}
		if !strings.Contains(tool.Description, c.desc) {
			t.Errorf("%s %v: description lacks %q: %s", c.mode, c.hosts, c.desc, tool.Description)
		}
	}
}

// TestWaitForBlocksOtherHosts: by default port and url refuse anything but
// this host, at once and naming --wait-hosts. Only documentation addresses
// are used here, as these calls would really connect if the check failed.
func TestWaitForBlocksOtherHosts(t *testing.T) {
	cs := connect(t, Config{})
	start := time.Now()
	for _, args := range []map[string]any{
		{"url": "http://192.0.2.10/latest/meta-data/iam/security-credentials/", "contains": "a"},
		{"url": "http://[::ffff:192.0.2.10]/latest/meta-data/"},
		{"url": "https://198.51.100.7/", "insecure": true},
		{"url": "http://[2001:db8::1]:8080/"},
		{"port": "192.0.2.10:22"},
		{"port": "[::ffff:c000:20a]:80", "closed": true},
		{"port": "[2001:db8::1]:443"},
	} {
		args["timeout"] = 5
		out, isErr := call(t, cs, "wait_for", args)
		if !isErr || !strings.Contains(out, "is not an allowed destination") || !strings.Contains(out, "--wait-targets") {
			t.Errorf("wait_for(%v) = %q (error %v), want refused naming --wait-targets", args, out, isErr)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("blocked waits took %s, want an error at once", d)
	}
	// A redirect to a destination that is not allowed fails the same way,
	// without naming it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://192.0.2.10/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()
	start = time.Now()
	fails(t, cs, "wait_for", map[string]any{"url": srv.URL, "timeout": 5}, "redirected to a destination that is not allowed")
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("blocked redirect took %s, want an error at once", d)
	}
}

// TestWaitBlocksMetadata: by default port and url refuse the cloud
// metadata address in each of its forms, without a connection attempt
// (testPolicy fails the test on one). Redirects to it are covered by
// TestWaitURLRedirectPolicy.
func TestWaitBlocksMetadata(t *testing.T) {
	pol := testPolicy(t, nil, false)
	for _, in := range []waitIn{
		{URL: "http://169.254.169.254/latest/meta-data/iam/security-credentials/", Contains: "a"},
		{URL: "http://[::ffff:169.254.169.254]/latest/meta-data/"},
		{URL: "http://[::ffff:a9fe:a9fe]/latest/meta-data/"},
		{URL: "https://169.254.169.254/", Insecure: true},
		{URL: "http://metadata.example.com/latest/meta-data/"},
		{Port: "169.254.169.254:80"},
		{Port: "[::ffff:169.254.169.254]:80", Closed: true},
		{Port: "[fd00:ec2::254]:80"},
		{Port: "metadata.example.com:80"},
	} {
		check := portOrURL(t, in, pol)
		got, seen, err := check(context.Background())
		if got || asBlocked(err) == nil || !strings.Contains(err.Error(), "--wait-targets") {
			t.Errorf("%+v: %v, %q, %v; want refused naming --wait-targets", in, got, seen, err)
		}
	}
}

// portOrURL returns the port or url check for in.
func portOrURL(t *testing.T, in waitIn, pol *netPolicy) waitCheck {
	t.Helper()
	check, _, err := waitURL(in, pol)
	if in.Port != "" {
		check, _, err = waitPort(in, pol)
	}
	if err != nil {
		t.Fatal(err)
	}
	return check
}

// TestNetPolicyControl: the address a socket connects to is checked again,
// just before it connects.
func TestNetPolicyControl(t *testing.T) {
	for _, c := range []struct {
		hosts         []string
		network, addr string
		ok            bool
	}{
		{nil, "tcp4", "127.0.0.1:80", true},
		{nil, "tcp6", "[::1]:80", true},
		{nil, "tcp6", "[::ffff:127.0.0.1]:80", true},
		{nil, "tcp4", "169.254.169.254:80", false},
		{nil, "tcp6", "[::ffff:a9fe:a9fe]:80", false},
		{nil, "tcp6", "[fd00:ec2::254]:80", false},
		{nil, "tcp4", "192.0.2.10:22", false},
		{nil, "tcp4", "not an address", false},
		{[]string{"192.0.2.0/24"}, "tcp4", "192.0.2.10:22", true},
		{[]string{"*"}, "tcp4", "169.254.169.254:80", true},
	} {
		err := testPolicy(t, c.hosts, false).control(c.network, c.addr, nil)
		if c.ok && err != nil || !c.ok && asBlocked(err) == nil {
			t.Errorf("%v: control(%s, %s) = %v, want allowed %v", c.hosts, c.network, c.addr, err, c.ok)
		}
	}
	// dial uses it: an address allowed when it was looked at but not when
	// the socket connects (as if it changed in between) is refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	p := testPolicy(t, nil, false)
	var looks atomic.Int32
	p.local = func(netip.Addr) bool { return looks.Add(1) == 1 }
	c, err := p.dial(context.Background(), "tcp", ln.Addr().String(), 2*time.Second)
	if err == nil {
		c.Close()
	}
	if asBlocked(err) == nil || looks.Load() != 2 {
		t.Errorf("dial with the address refused on the socket: %v (%d checks), want refused", err, looks.Load())
	}
	// In block the rules are checked on the connecting socket too, so a name
	// whose other addresses were allowed cannot slip this one through.
	p = testPolicyMode(t, WaitModeBlock, []string{"127.0.0.0/8"}, false)
	if err := p.control("tcp4", "127.0.0.1:80", nil); asBlocked(err) == nil || !strings.Contains(err.Error(), "--wait-targets") {
		t.Errorf("block control(127.0.0.1) = %v, want refused", err)
	}
}

// zoneHost stands in for hostAddrs on a host with fe80::1 on docker0
// (index 3) and fe80::2 on eth0 (index 2), where the router is fe80::1 too.
func zoneHost(zone string) ([]netip.Addr, error) {
	a, ok := map[string]string{
		"":        "127.0.0.1,::1,192.0.2.5,fe80::2,fe80::1",
		"lo":      "127.0.0.1,::1",
		"1":       "127.0.0.1,::1",
		"eth0":    "192.0.2.5,fe80::2",
		"2":       "192.0.2.5,fe80::2",
		"docker0": "fe80::1",
		"3":       "fe80::1",
	}[zone]
	if !ok {
		return nil, errors.New("no such interface")
	}
	var out []netip.Addr
	for _, s := range strings.Split(a, ",") {
		out = append(out, netip.MustParseAddr(s))
	}
	return out, nil
}

// TestNetPolicyZone: an address with an IPv6 zone is this host only if
// the interface the zone names, by name or index, has it. The zone goes
// through to the dial and to the check on the socket.
func TestNetPolicyZone(t *testing.T) {
	for _, c := range []struct {
		hosts []string
		addr  string
		ok    bool
		dial  string // the address dialed, if not addr
	}{
		{nil, "[fe80::1%eth0]:22", false, ""}, // the router
		{nil, "[fe80::1%2]:22", false, ""},
		{nil, "[fe80::1%docker0]:22", true, ""},
		{nil, "[fe80::1%3]:22", true, ""},
		{nil, "[fe80::2%eth0]:22", true, ""},
		{nil, "[fe80::2%docker0]:22", false, ""},
		{nil, "[fe80::1%wlan9]:22", false, ""},
		{nil, "[fe80::1]:22", true, ""}, // no zone: an address of any interface
		{nil, "[::1%lo]:22", true, ""},
		{nil, "[::1%eth0]:22", false, ""},
		{nil, "[::ffff:127.0.0.1%eth0]:22", true, "127.0.0.1:22"}, // IPv4 has no zone
		{[]string{"fe80::1"}, "[fe80::1%eth0]:22", true, ""},
		{[]string{"fe80::/10"}, "[fe80::1%2]:22", true, ""},
	} {
		p := testPolicy(t, c.hosts, false)
		p.local = func(ip netip.Addr) bool { return localAddr(ip, zoneHost) }
		if err := p.control("tcp6", c.addr, nil); c.ok && err != nil || !c.ok && asBlocked(err) == nil {
			t.Errorf("%v: control(%s) = %v, want allowed %v", c.hosts, c.addr, err, c.ok)
		}
		want := c.addr
		if c.dial != "" {
			want = c.dial
		}
		var dialed []string
		p.connect = func(_ context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			if d.Control == nil {
				t.Errorf("%s: dialed without the check on the socket", addr)
			} else if err := d.Control(network, addr, nil); err != nil {
				return nil, err
			}
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}
		for _, in := range []waitIn{
			{Port: c.addr},
			{URL: "http://" + strings.Replace(c.addr, "%", "%25", 1) + "/"},
		} {
			dialed = nil
			_, seen, err := portOrURL(t, in, p)(context.Background())
			switch dest := in.Port + in.URL; {
			case !c.ok && (asBlocked(err) == nil || len(dialed) > 0):
				t.Errorf("%v %s: %q, %v, dialed %v; want refused without a dial", c.hosts, dest, seen, err, dialed)
			case !c.ok && strings.Contains(err.Error(), "%"):
				t.Errorf("%v %s: %v; want the address without its zone", c.hosts, dest, err)
			case c.ok && (err != nil || len(dialed) == 0 || slices.ContainsFunc(dialed, func(a string) bool { return a != want })):
				t.Errorf("%v %s: %q, %v, dialed %v; want %s dialed", c.hosts, dest, seen, err, dialed, want)
			}
		}
	}
	// A rule for a link-local address matches it on every link, so it
	// reaches other machines even if the address is also this host's.
	for _, c := range []struct {
		hosts []string
		open  bool
	}{
		{[]string{"192.0.2.5"}, false},
		{[]string{"fe80::1"}, true},
	} {
		p := testPolicy(t, c.hosts, false)
		p.local = func(ip netip.Addr) bool { return localAddr(ip, zoneHost) }
		if got := p.openWorld(); got != c.open {
			t.Errorf("%v: openWorld = %v, want %v", c.hosts, got, c.open)
		}
	}
}

// TestHostAddrsDown: an interface that is down has no addresses of this
// host. kube-proxy in IPVS mode puts the Service addresses it forwards to
// other machines on kube-ipvs0, which it leaves down.
func TestHostAddrsDown(t *testing.T) {
	list := []net.Interface{
		{Index: 1, Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
		{Index: 2, Name: "eth0", Flags: net.FlagUp},
		{Index: 9, Name: "kube-ipvs0"},
	}
	addrsOf := func(name string) []net.Addr {
		var out []net.Addr
		for _, s := range strings.Split(map[string]string{
			"lo":   "127.0.0.1/8,::1/128",
			"eth0": "192.0.2.5/24,fe80::2/64",
			// 192.0.2.5 as well, as for a Service on the node's address.
			"kube-ipvs0": "198.51.100.10/32,fe80::9/64,192.0.2.5/32",
		}[name], ",") {
			ip, n, err := net.ParseCIDR(s)
			if err != nil {
				t.Fatal(err)
			}
			n.IP = ip
			out = append(out, n)
		}
		return out
	}
	var upReads atomic.Int32 // interfaces that are up read on their own
	h := ifHooks{
		all: func() ([]net.Addr, error) {
			var out []net.Addr
			for _, ifi := range list {
				out = append(out, addrsOf(ifi.Name)...)
			}
			return out, nil
		},
		ifs: func() ([]net.Interface, error) { return list, nil },
		addrs: func(ifi *net.Interface) ([]net.Addr, error) {
			if ifi.Flags&net.FlagUp != 0 {
				upReads.Add(1)
			}
			return addrsOf(ifi.Name), nil
		},
	}
	own := func(zone string) ([]netip.Addr, error) { return upAddrs(zone, h) }
	for addr, want := range map[string]bool{
		"192.0.2.5":          true, // also on eth0
		"fe80::2":            true,
		"fe80::2%eth0":       true,
		"fe80::2%2":          true,
		"198.51.100.10":      false,
		"fe80::9":            false,
		"fe80::9%kube-ipvs0": false,
		"fe80::9%9":          false,
		"fe80::2%kube-ipvs0": false,
	} {
		if got := localAddr(netip.MustParseAddr(addr), own); got != want {
			t.Errorf("localAddr(%s) = %v, want %v", addr, got, want)
		}
	}
	// Without a zone, only the interfaces that are down are read on their
	// own: one read each would read every address once per interface.
	upReads.Store(0)
	if _, err := own(""); err != nil || upReads.Load() != 0 {
		t.Errorf(`own(""): %v, read %d interfaces that are up on their own, want none`, err, upReads.Load())
	}
	// So port and url refuse it by default, without a connection attempt.
	p := testPolicy(t, nil, false)
	p.local = func(ip netip.Addr) bool { return localAddr(ip, own) }
	for _, in := range []waitIn{{Port: "198.51.100.10:80"}, {URL: "http://198.51.100.10/"}, {Port: "[fe80::9%kube-ipvs0]:80"}} {
		if _, seen, err := portOrURL(t, in, p)(context.Background()); asBlocked(err) == nil {
			t.Errorf("%+v: %q, %v; want refused", in, seen, err)
		}
	}
}

// TestWaitForOwnZonedAddress: with this host's interfaces, an IPv6 address
// with a zone is allowed on the interface that has it, named or by index,
// and refused on another one.
func TestWaitForOwnZonedAddress(t *testing.T) {
	ifs, err := net.Interfaces()
	if err != nil {
		t.Skip(err)
	}
	addrsOf := func(ifi net.Interface) []netip.Addr {
		as, _ := ifi.Addrs()
		var out []netip.Addr
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok {
				if ip, ok := netip.AddrFromSlice(n.IP); ok && ip.Is6() && !ip.Is4In6() {
					out = append(out, ip)
				}
			}
		}
		return out
	}
	// An IPv6 address of an interface that is up, link-local if there is
	// one, and an interface without it.
	var own netip.Addr
	var on, other *net.Interface
	for i := range ifs {
		if ifs[i].Flags&net.FlagUp == 0 {
			continue
		}
		for _, a := range addrsOf(ifs[i]) {
			if !own.IsValid() || a.IsLinkLocalUnicast() && !own.IsLinkLocalUnicast() {
				own, on = a, &ifs[i]
			}
		}
	}
	if on == nil {
		t.Skip("no IPv6 address")
	}
	for i := range ifs {
		if ifs[i].Index != on.Index && !slices.Contains(addrsOf(ifs[i]), own) {
			other = &ifs[i]
		}
	}
	zoned := func(zone string) netip.Addr { return own.WithZone(zone) }
	for zone, want := range map[string]bool{on.Name: true, strconv.Itoa(on.Index): true, "gomcp-no-such-interface": false} {
		if got := isLocalAddr(zoned(zone)); got != want {
			t.Errorf("isLocalAddr(%s) = %v, want %v", zoned(zone), got, want)
		}
	}
	if other != nil {
		for _, zone := range []string{other.Name, strconv.Itoa(other.Index)} {
			if isLocalAddr(zoned(zone)) {
				t.Errorf("isLocalAddr(%s) = true, but %s has %s", zoned(zone), on.Name, own)
			}
		}
	}
	// The dial and the check on its socket get the zone.
	ln, err := net.Listen("tcp", net.JoinHostPort(zoned(on.Name).String(), "0"))
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	cs := connect(t, Config{})
	addr := net.JoinHostPort(zoned(strconv.Itoa(on.Index)).String(), port)
	contains(t, ok(t, cs, "wait_for", map[string]any{"port": addr, "timeout": 5}), "open: yes")
	if other != nil {
		addr := net.JoinHostPort(zoned(strconv.Itoa(other.Index)).String(), port)
		fails(t, cs, "wait_for", map[string]any{"port": addr, "timeout": 5}, "is not an allowed destination")
	}
}

// TestNetPolicyDialShare: when a name has several allowed addresses, one
// that does not answer leaves time for the next.
func TestNetPolicyDialShare(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	// dual.example.com is 192.0.2.10, which does not answer, then 127.0.0.1.
	pol := testPolicy(t, []string{"192.0.2.0/24", "127.0.0.1"}, true)
	check := portOrURL(t, waitIn{Port: "dual.example.com:" + port}, pol)
	if got, seen, err := check(context.Background()); !got || err != nil {
		t.Errorf("port on the second address: %v, %q, %v; want connected", got, seen, err)
	}

	for _, c := range []struct {
		left time.Duration
		n    int
		want time.Duration
	}{
		{2 * time.Second, 1, 2 * time.Second},
		{2 * time.Second, 2, time.Second},
		{2 * time.Second, 8, minDialShare},
		{10 * time.Second, 4, 2500 * time.Millisecond},
		{300 * time.Millisecond, 3, 300 * time.Millisecond},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), c.left)
		sctx, scancel := dialShare(ctx, c.n)
		end, _ := sctx.Deadline()
		if got := time.Until(end); got > c.want || got < c.want-250*time.Millisecond {
			t.Errorf("share of %s for %d addresses = %s, want %s", c.left, c.n, got, c.want)
		}
		scancel()
		cancel()
	}
}

// TestWaitForPortWithoutHost: ":port", as servers log a listen address,
// means this host, as a bare port does.
func TestWaitForPortWithoutHost(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	out := ok(t, connect(t, Config{}), "wait_for", map[string]any{"port": ":" + port, "timeout": 5})
	contains(t, out, "port 127.0.0.1:"+port+" open: yes")
}

// TestWaitForModes: each mode decides through the tool itself. 192.0.2.10 is
// a documentation address: allowed means it is dialed and times out, refused
// means the wait fails at once without one.
func TestWaitForModes(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	loop := ln.Addr().String()
	const remote = "192.0.2.10:22"
	for _, c := range []struct {
		mode  WaitMode
		hosts []string
		port  string
		ok    bool // allowed: not refused at once
	}{
		{WaitModeLocal, nil, loop, true},
		{WaitModeLocal, []string{"192.0.2.0/24"}, remote, false}, // rules unused
		{WaitModeLocal, []string{"192.0.2.0/24"}, loop, true},
		{WaitModeAllow, []string{"192.0.2.0/24"}, remote, true},
		{WaitModeAllow, []string{"10.0.0.0/8"}, remote, false},
		{WaitModeAllow, []string{"10.0.0.0/8"}, loop, true}, // this host always
		{WaitModeBlock, nil, loop, true},
		{WaitModeBlock, []string{"10.0.0.0/8"}, loop, true},
		{WaitModeBlock, []string{"127.0.0.0/8"}, loop, false},
		{WaitModeOpen, nil, remote, true},
		{WaitModeOpen, []string{"169.254.169.254"}, remote, true}, // rules unused
	} {
		cs := connect(t, Config{WaitMode: c.mode, WaitTargets: c.hosts})
		out, isErr := call(t, cs, "wait_for", map[string]any{"port": c.port, "timeout": 3})
		refused := isErr && strings.Contains(out, "is not an allowed destination")
		switch {
		case c.ok && refused:
			t.Errorf("%s %v %s: %q, want allowed", c.mode, c.hosts, c.port, out)
		case !c.ok && !refused:
			t.Errorf("%s %v %s: %q (error %v), want refused", c.mode, c.hosts, c.port, out, isErr)
		}
	}
}

// TestWaitForOwnAddress: the addresses of this host's interfaces are
// allowed by default.
func TestWaitForOwnAddress(t *testing.T) {
	own := ownAddr(t)
	ln, err := net.Listen("tcp", net.JoinHostPort(own.String(), "0"))
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	contains(t, ok(t, connect(t, Config{}), "wait_for", map[string]any{"port": ln.Addr().String(), "timeout": 5}), "open: yes")
}

// TestNetPolicyRules runs port and url checks against a server on
// 127.0.0.1 that only the rules may allow.
func TestNetPolicyRules(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("hello")) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port := u.Port()
	for _, c := range []struct {
		hosts     []string
		host      string
		port, url bool // allowed in port and in url mode
	}{
		{nil, "127.0.0.1", false, false},
		{[]string{"127.0.0.1"}, "127.0.0.1", true, true},
		{[]string{"127.0.0.0/8"}, "127.0.0.1", true, true},
		{[]string{"::ffff:127.0.0.0/104"}, "127.0.0.1", true, true},
		{[]string{"192.0.2.0/24"}, "127.0.0.1", false, false},
		{[]string{"*"}, "127.0.0.1", true, true},
		{[]string{"*"}, "app.example.com", true, true},
		{[]string{"app.example.com"}, "app.example.com", true, true},
		{[]string{"App.Example.COM"}, "app.EXAMPLE.com", true, true},
		{[]string{"app.example.com"}, "127.0.0.1", false, false},
		// A rule allows a name only as written: with a trailing dot it is
		// another DNS name, looked up without the search domains.
		{[]string{"app.example.com"}, "app.example.com.", false, false},
		{[]string{"App.Example.COM."}, "app.example.com.", true, true},
		{[]string{"app.example.com."}, "app.example.com", false, false},
		// Only ASCII letters match whatever their case: Unicode case
		// mapping would make these the allowed name, but each is another
		// one. In url mode net/http looks up a name's IDNA form, which
		// maps the Kelvin sign to 'k' (the allowed name itself), or, if it
		// cannot ('_' in the name), the name as it is.
		{[]string{"wiki.example.com"}, "w\u0130ki.example.com", false, false},
		{[]string{"wiki.example.com"}, "wi\u212Ai.example.com", false, true},
		{[]string{"wiki_1.example.com"}, "w\u0130ki_1.example.com", false, false},
		{[]string{"wiki_1.example.com"}, "wi\u212Ai_1.example.com", false, false},
		// A name that is not allowed must resolve to an allowed address.
		{[]string{"app.example.com"}, "other.example.com", false, false},
		{[]string{"127.0.0.1"}, "other.example.com", true, true},
		{[]string{"127.0.0.1"}, "metadata.example.com", false, false},
		// Of a name's addresses only the allowed ones are dialed.
		{[]string{"127.0.0.1"}, "mixed.example.com", true, true},
	} {
		pol := testPolicy(t, c.hosts, true)
		addr := net.JoinHostPort(c.host, port)
		portCheck, _, err := waitPort(waitIn{Port: addr}, pol)
		if err != nil {
			t.Fatal(err)
		}
		urlCheck, _, err := waitURL(waitIn{URL: "http://" + addr + "/", Contains: "hello"}, pol)
		if err != nil {
			t.Fatal(err)
		}
		for mode, check := range map[string]waitCheck{"port": portCheck, "url": urlCheck} {
			want := c.port
			if mode == "url" {
				want = c.url
			}
			got, seen, err := check(context.Background())
			switch {
			case want && (!got || err != nil):
				t.Errorf("%v %s %s: %v, %q, %v; want allowed", c.hosts, mode, c.host, got, seen, err)
			case !want && asBlocked(err) == nil:
				t.Errorf("%v %s %s: %v, %q, %v; want blocked", c.hosts, mode, c.host, got, seen, err)
			case !want && strings.Contains(err.Error(), "169.254"):
				t.Errorf("%v %s %s: %v tells what the name resolves to", c.hosts, mode, c.host, err)
			}
		}
	}
}

// TestNetPolicyBlock: block allows anything but its rules, which win even
// over this host's own addresses, and a name only when every address it
// resolves to is allowed. A name cannot be a rule itself (see
// TestWaitModeParse), so only its addresses can refuse it.
func TestNetPolicyBlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("hello")) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port := u.Port()
	for _, c := range []struct {
		hosts []string
		host  string
		ok    bool
	}{
		{nil, "127.0.0.1", true}, // ruled out nothing: anything goes
		{[]string{"192.0.2.0/24"}, "127.0.0.1", true},
		{[]string{"127.0.0.0/8"}, "127.0.0.1", false},
		{[]string{"127.0.0.1"}, "127.0.0.1", false},
		{[]string{"::ffff:127.0.0.0/104"}, "127.0.0.1", false},
		// app.example.com resolves to 127.0.0.1, which the rule refuses.
		{[]string{"127.0.0.1"}, "app.example.com", false},
		{[]string{"192.0.2.0/24"}, "app.example.com", true},
		// A name is allowed only if every address it has is.
		{[]string{"127.0.0.1"}, "mixed.example.com", false},
		{[]string{"127.0.0.1"}, "other.example.com", false},
		{[]string{"192.0.2.0/24"}, "other.example.com", true},
	} {
		// Not remote: block lets this host's own addresses through unless a
		// rule refuses them, which is exactly what is tested here.
		pol := testPolicyMode(t, WaitModeBlock, c.hosts, false)
		addr := net.JoinHostPort(c.host, port)
		for _, check := range []waitCheck{portOrURL(t, waitIn{Port: addr}, pol),
			portOrURL(t, waitIn{URL: "http://" + addr + "/", Contains: "hello"}, pol)} {
			got, seen, err := check(context.Background())
			switch {
			case c.ok && (!got || err != nil):
				t.Errorf("%v %s: %v, %q, %v; want allowed", c.hosts, c.host, got, seen, err)
			case !c.ok && asBlocked(err) == nil:
				t.Errorf("%v %s: %v, %q, %v; want refused", c.hosts, c.host, got, seen, err)
			case !c.ok && !strings.Contains(err.Error(), "--wait-targets"):
				t.Errorf("%v %s: %v does not say what to change", c.hosts, c.host, err)
			}
		}
	}
}

// TestNetPolicyBlockOffHost: block is the opposite of local, so an address
// no rule refuses is reachable wherever it is. Every other block test here
// runs with this host's own addresses, where reaching them is expected in
// every mode, so this one turns local off and would pass on a policy that
// only ever allowed this host.
func TestNetPolicyBlockOffHost(t *testing.T) {
	for _, c := range []struct {
		hosts []string
		ip    string
		ok    bool
	}{
		{nil, "198.51.100.7", true}, // nothing ruled out
		{nil, "203.0.113.9", true},
		{[]string{"192.0.2.0/24"}, "198.51.100.7", true},
		{[]string{"192.0.2.0/24"}, "192.0.2.10", false},
		{[]string{"198.51.100.7"}, "198.51.100.7", false},
		{[]string{"198.51.100.0/24"}, "198.51.100.7", false}, // a CIDR refuses its range
		{[]string{"169.254.169.254", "fd00:ec2::254/128"}, "169.254.169.254", false},
		{[]string{"169.254.169.254"}, "198.51.100.7", true},
		{[]string{"169.254.169.254"}, "fd00:ec2::1", true},
		{[]string{"2001:db8::/32"}, "2001:db8::5", false},
		{[]string{"2001:db8::/32"}, "2001:db9::5", true},
		// A rule for a mapped address refuses the plain one it reaches.
		{[]string{"::ffff:192.0.2.10"}, "192.0.2.10", false},
	} {
		p := testPolicyMode(t, WaitModeBlock, c.hosts, true) // nothing is this host
		if got := p.allowedIP(netip.MustParseAddr(c.ip)); got != c.ok {
			t.Errorf("%v: allowedIP(%s) = %v, want %v", c.hosts, c.ip, got, c.ok)
		}
		addr := net.JoinHostPort(c.ip, "80") // brackets an IPv6 address
		if err := p.control("tcp", addr, nil); c.ok && err != nil || !c.ok && asBlocked(err) == nil {
			t.Errorf("%v: control(%s) = %v, want allowed %v", c.hosts, c.ip, err, c.ok)
		}
	}
}

// TestNetPolicyBlockMixedName: in block a name is allowed only if every
// address it resolves to is. One refused address is enough, since it can be
// the one that answers: a name with the cloud metadata address and an
// ordinary one must not slip past a rule for the metadata address.
func TestNetPolicyBlockMixedName(t *testing.T) {
	for _, c := range []struct {
		hosts  []string
		addrs  []string
		ok     bool
		reason string
	}{
		{[]string{"169.254.169.254"}, []string{"169.254.169.254", "198.51.100.7"}, false, "one address refused"},
		{[]string{"169.254.169.254"}, []string{"198.51.100.7", "169.254.169.254"}, false, "refused whichever order"},
		{[]string{"169.254.169.254"}, []string{"198.51.100.7", "203.0.113.9"}, true, "none refused"},
		{[]string{"169.254.169.254"}, []string{"169.254.169.254"}, false, "the only address"},
		{nil, []string{"169.254.169.254", "198.51.100.7"}, true, "nothing ruled out"},
	} {
		p := testPolicyMode(t, WaitModeBlock, c.hosts, true)
		p.lookup = func(context.Context, string) ([]netip.Addr, error) {
			var out []netip.Addr
			for _, a := range c.addrs {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		}
		_, err := p.dial(context.Background(), "tcp", "mixed.example.com:80", time.Second)
		switch {
		case c.ok && asBlocked(err) != nil:
			t.Errorf("%v (%v): %v, want allowed (%s)", c.hosts, c.addrs, err, c.reason)
		case !c.ok && asBlocked(err) == nil:
			t.Errorf("%v (%v): %v, want refused (%s)", c.hosts, c.addrs, err, c.reason)
		case !c.ok && !strings.Contains(err.Error(), "--wait-targets"):
			t.Errorf("%v (%v): %v does not say what to change", c.hosts, c.addrs, err)
		case !c.ok && strings.Contains(err.Error(), "so this one is listed there") &&
			len(c.addrs) > 1 && !strings.Contains(err.Error(), "one of the addresses"):
			// The name is not listed; one of its addresses is.
			t.Errorf("%v (%v): %v blames the name, want the address", c.hosts, c.addrs, err)
		}
	}
}

// TestNetPolicyWildcardMode: "*" is a rule of the allow mode only. In local
// the rules are parsed but unused, so a wildcard must not widen the policy
// that the tool description promises.
func TestNetPolicyWildcardMode(t *testing.T) {
	remote := netip.MustParseAddr("198.51.100.7")
	local := testPolicyMode(t, WaitModeLocal, []string{"*"}, true)
	if local.allowedIP(remote) {
		t.Error("local with *: remote address allowed, want refused")
	}
	if local.openWorld() {
		t.Error("local with *: openWorld true, want false")
	}
	if !strings.Contains(local.reach(), "targets are set but unused") {
		t.Errorf("local with *: reach %q", local.reach())
	}
	allow := testPolicyMode(t, WaitModeAllow, []string{"*"}, true)
	if !allow.allowedIP(remote) || !allow.openWorld() {
		t.Error("allow with *: remote address refused or not open world")
	}
	// Through the dial, where trusting "*" also skips the check on the
	// connecting socket: the stub fails the test on an address it is not
	// meant to reach, so this passes only if the wildcard is not trusted.
	for _, c := range []struct {
		mode WaitMode
		ok   bool
	}{{WaitModeLocal, false}, {WaitModeAllow, true}, {WaitModeOpen, true}} {
		p := testPolicyMode(t, c.mode, []string{"*"}, true)
		_, err := p.dial(context.Background(), "tcp", "198.51.100.7:80", time.Second)
		switch {
		case c.ok && asBlocked(err) != nil:
			t.Errorf("%s with *: %v, want the dial to happen", c.mode, err)
		case !c.ok && asBlocked(err) == nil:
			t.Errorf("%s with *: %v, want refused", c.mode, err)
		}
	}
}

// TestWaitURLRedirectPolicy: every redirect hop is checked. A refused one
// is not named, as the server chose it.
func TestWaitURLRedirectPolicy(t *testing.T) {
	var target atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/go" {
			http.Redirect(w, r, target.Load().(string), http.StatusFound)
			return
		}
		if r.URL.Path == "/loop" {
			http.Redirect(w, r, "/loop", http.StatusFound)
			return
		}
		w.Write([]byte("landed"))
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	pol := testPolicy(t, nil, false) // this host only
	run := func(u string) (bool, string, error) {
		check, _, err := waitURL(waitIn{URL: u}, pol)
		if err != nil {
			t.Fatal(err)
		}
		return check(context.Background())
	}
	for _, c := range []struct {
		target  string
		blocked bool
	}{
		{"http://metadata.example.com/latest/meta-data/", true},
		{"http://169.254.169.254/", true},
		{"http://[::ffff:169.254.169.254]/", true},
		{"http://[fe80::1%25SECRET%20zone]/", true},           // a zone can be any text
		{"http://app.example.com:" + port + "/landed", false}, // resolves to loopback
	} {
		target.Store(c.target)
		got, seen, err := run(srv.URL + "/go")
		if !c.blocked {
			if !got || err != nil {
				t.Errorf("redirect to %s: %v, %q, %v; want followed", c.target, got, seen, err)
			}
			continue
		}
		if asBlocked(err) == nil || !strings.Contains(err.Error(), "redirected to a destination that is not allowed") ||
			strings.Contains(err.Error(), "metadata") || strings.Contains(err.Error(), "169.254") || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("redirect to %s: %v, %q, %v; want refused without naming it", c.target, got, seen, err)
		}
	}
	// Asked for, a destination is named.
	if _, _, err := run("http://metadata.example.com/"); asBlocked(err) == nil || !strings.Contains(err.Error(), "metadata.example.com is not an allowed destination") {
		t.Errorf("metadata.example.com: %v, want refused naming it", err)
	}
	target.Store("ftp://127.0.0.1/")
	if _, seen, err := run(srv.URL + "/go"); err != nil || seen != "request: "+errRedirectScheme.Error() {
		t.Errorf("redirect to ftp: %q, %v", seen, err)
	}
	if _, seen, err := run(srv.URL + "/loop"); err != nil || seen != "request: "+errTooManyRedirects.Error() {
		t.Errorf("redirect loop: %q, %v", seen, err)
	}
}

// TestWaitURLRedirectFlagReset: a redirect one check followed does not
// make a later check's refusal of the URL asked for unnamed. The checks of
// one wait share a client, so each must forget the last one's redirect.
func TestWaitURLRedirectFlagReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/go" {
			_, port, _ := net.SplitHostPort(r.Host)
			http.Redirect(w, r, "http://app.example.com:"+port+"/landed", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable) // not ready: the wait goes on
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	pol := testPolicy(t, nil, false) // this host only
	var moved atomic.Bool            // flip.example.com's answer changes, as DNS can
	lookup := pol.lookup
	pol.lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		if lowerASCII(host) != "flip.example.com" {
			return lookup(ctx, host)
		}
		if moved.Load() {
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	check, _, err := waitURL(waitIn{URL: "http://flip.example.com:" + port + "/go"}, pol)
	if err != nil {
		t.Fatal(err)
	}
	if got, seen, err := check(context.Background()); got || err != nil || !strings.Contains(seen, "503") {
		t.Fatalf("check 1: %v, %q, %v; want redirect followed to a 503", got, seen, err)
	}
	moved.Store(true)
	got, seen, err := check(context.Background())
	if asBlocked(err) == nil || !strings.Contains(err.Error(), "flip.example.com is not an allowed destination") ||
		strings.Contains(err.Error(), "redirected to") {
		t.Errorf("check 2: %v, %q, %v; want the URL asked for refused naming it", got, seen, err)
	}
}

// serveRaw answers each connection on a local listener with reply after
// reading the request, then closes it.
func serveRaw(t *testing.T, reply string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.SetDeadline(time.Now().Add(5 * time.Second))
			c.Read(make([]byte, 4096))
			c.Write([]byte(reply))
			c.Close()
		}
	}()
	return ln.Addr().String()
}

// TestWaitURLDoesNotEchoResponse: what a service that does not speak HTTP
// sends never reaches the result, nor a reason phrase of the server's.
func TestWaitURLDoesNotEchoResponse(t *testing.T) {
	pol := testPolicy(t, nil, false)
	for _, c := range []struct {
		scheme, reply, want string
	}{
		// Go's errors quote the whole line, the status code or the version.
		{"http", "SECRET-1-no-space\r\n\r\n", "request: not a valid HTTP response"},
		{"http", "+OK SECRET-2 rest\r\n\r\n", "request: not a valid HTTP response"},
		{"http", "SECRET-3 200 OK\r\n\r\n", "request: not a valid HTTP response"},
		{"http", "HTTP/1.1 503 SECRET-4\r\nContent-Length: 0\r\n\r\n", "status 503 Service Unavailable, 0 body bytes"},
		{"http", "HTTP/1.1 799 SECRET-5\r\nContent-Length: 0\r\n\r\n", "status 799, 0 body bytes"},
		{"https", "SECRET-6 not tls\r\n\r\n", "request: TLS handshake failed"},
	} {
		check, _, err := waitURL(waitIn{URL: c.scheme + "://" + serveRaw(t, c.reply) + "/"}, pol)
		if err != nil {
			t.Fatal(err)
		}
		_, seen, err := check(context.Background())
		if err != nil || seen != c.want && !strings.HasPrefix(seen, c.want) || strings.Contains(seen, "SECRET") {
			t.Errorf("%q: seen %q, %v; want %q", c.reply, seen, err, c.want)
		}
	}
	// Through the tool, as the timeout's "last seen".
	addr := serveRaw(t, "SECRET-7-redis-like\r\n")
	out, isErr := call(t, connect(t, Config{}), "wait_for", map[string]any{"url": "http://" + addr + "/", "timeout": 1})
	if !isErr || !strings.Contains(out, "last seen: request: not a valid HTTP response") || strings.Contains(out, "SECRET") {
		t.Errorf("wait_for on a non-HTTP service: %q", out)
	}
}

func TestWaitPortFailures(t *testing.T) {
	pol := testPolicy(t, nil, false)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	check, _, err := waitPort(waitIn{Port: addr, Closed: true}, pol)
	if err != nil {
		t.Fatal(err)
	}
	if got, seen, err := check(context.Background()); !got || seen != "connect: connection refused" || err != nil {
		t.Errorf("closed port: %v, %q, %v", got, seen, err)
	}
	check, _, _ = waitPort(waitIn{Port: "nowhere.example.com:22"}, pol)
	if got, seen, err := check(context.Background()); got || seen != "connect: DNS lookup failed: no such host" || err != nil {
		t.Errorf("unknown name: %v, %q, %v", got, seen, err)
	}
}
