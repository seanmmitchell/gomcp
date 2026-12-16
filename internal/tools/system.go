package tools

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/user"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/seanmmitchell/gomcp/internal/version"
)

var started = time.Now()

// Host holds facts about the machine, read without root.
type Host struct {
	Hostname string
	OS       string // PRETTY_NAME from os-release, else GOOS
	Kernel   string
	Arch     string
	CPUs     int
	User     string
	UID      string
	Home     string
	Sudo     string // "root", "passwordless", "password required", "unavailable"

	Uptime          time.Duration // 0 if unknown
	Load            [3]float64
	LoadOK          bool
	MemTotal        int64 // bytes; 0 if unknown
	MemAvailable    int64 // bytes, negative when unknown
	SwapTotal       int64
	SwapFree        int64
	DiskTotal       int64 // of /, bytes; 0 if unknown
	DiskFree        int64 // available to unprivileged users
	DiskUsedPercent float64
}

// ReadHost gathers the host facts. It runs `sudo -n true` once to see
// whether passwordless sudo works.
func ReadHost(ctx context.Context) Host {
	h := Host{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Home: home()}
	h.Hostname, _ = os.Hostname()
	if kv := readKV("/etc/os-release", "="); kv["PRETTY_NAME"] != "" {
		h.OS = strings.Trim(kv["PRETTY_NAME"], `"`)
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		h.Kernel = strings.TrimSpace(string(b))
	} else if runtime.GOOS != "windows" && have("uname") { // Git Bash's uname reports MSYS
		out, _ := output(ctx, runOpts{Timeout: 5 * time.Second}, "uname", "-r")
		h.Kernel = strings.TrimSpace(out)
	}
	if u, err := user.Current(); err == nil {
		h.User, h.UID = u.Username, u.Uid
	}
	switch {
	case isRoot():
		h.Sudo = "root"
	case !have("sudo"):
		h.Sudo = "unavailable"
	default:
		if res, err := run(ctx, runOpts{Timeout: 5 * time.Second}, "sudo", "-n", "true"); err == nil && res.ExitCode == 0 {
			h.Sudo = "passwordless"
		} else {
			h.Sudo = "password required"
		}
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			if s, err := strconv.ParseFloat(f[0], 64); err == nil {
				h.Uptime = time.Duration(s * float64(time.Second))
			}
		}
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(b)); len(f) >= 3 {
			h.LoadOK = true
			for i := range 3 {
				h.Load[i], _ = strconv.ParseFloat(f[i], 64)
			}
		}
	}
	h.readMemory(readKV("/proc/meminfo", ":"))
	if total, free, used, ok := diskUsage("/"); ok {
		h.DiskTotal, h.DiskFree, h.DiskUsedPercent = total, free, used
	}
	return h
}

func (h *Host) readMemory(mem map[string]string) {
	kb := func(k string) int64 {
		n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(mem[k]), " kB"), 10, 64)
		return n * 1024
	}
	h.MemTotal = kb("MemTotal")
	h.MemAvailable = -1
	if n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(mem["MemAvailable"]), " kB"), 10, 64); err == nil && n >= 0 {
		h.MemAvailable = n * 1024
	}
	h.SwapTotal, h.SwapFree = kb("SwapTotal"), kb("SwapFree")
}

// Summary describes the host in one sentence for the server instructions.
func (h Host) Summary() string {
	parts := []string{h.OS, h.Arch, fmt.Sprintf("%d vCPU", h.CPUs)}
	if h.MemTotal > 0 {
		parts = append(parts, humanSize(h.MemTotal)+"B RAM")
	}
	if h.DiskTotal > 0 {
		parts = append(parts, humanSize(h.DiskTotal)+"B disk")
	}
	s := fmt.Sprintf("%s (%s)", h.Hostname, strings.Join(parts, ", "))
	switch h.Sudo {
	case "root":
		s += ", as root"
	case "passwordless":
		s += fmt.Sprintf(", as user %s with passwordless sudo", h.User)
	default:
		s += fmt.Sprintf(", as user %s (no passwordless sudo)", h.User)
	}
	return s
}

// readKV parses KEY<sep>value lines (os-release, meminfo).
func readKV(path, sep string) map[string]string {
	m := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), sep); ok {
			m[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return m
}

func (h Host) memoryStatus() (string, string) {
	if h.MemAvailable < 0 {
		return humanSize(h.MemTotal) + "B total (available unknown)", ""
	}
	pct := 100 * float64(h.MemAvailable) / float64(h.MemTotal)
	var warning string
	if pct < 10 {
		warning = fmt.Sprintf("only %.0f%% of memory available", pct)
	}
	return fmt.Sprintf("%sB available of %sB (%.0f%% free)", humanSize(h.MemAvailable), humanSize(h.MemTotal), pct), warning
}

type healthIn struct{}

type procIn struct {
	toolJobOptions
	Filter string `json:"filter,omitempty" jsonschema:"only processes whose user or command line contains this text (case-insensitive)"`
	Sort   string `json:"sort,omitempty" jsonschema:"cpu (default), mem, pid or time"`
	Limit  int    `json:"limit,omitempty" jsonschema:"most processes to return (default 50)"`
}

func (r *registry) addHealth() {
	add(r, &mcp.Tool{
		Name:  "guest_health",
		Title: "Host health summary",
		Description: "One-call health check of this host: OS, kernel, uptime, load, memory, swap, disk usage " +
			"of /, open sessions, running background jobs, active MCP calls and their processes, failed systemd units, clock sync, the server's user and sudo access, and warnings for " +
			"anything that looks wrong. Start here when asked how the machine is doing.",
	}, false, r.health)
}

func (r *registry) health(ctx context.Context, _ healthIn) (string, error) {
	h := ReadHost(ctx)
	var warn []string
	var b strings.Builder
	field := func(k, v string) { fmt.Fprintf(&b, "%-10s %s\n", k+":", v) }

	field("host", h.Hostname)
	field("os", fmt.Sprintf("%s (%s/%s)", h.OS, runtime.GOOS, h.Arch))
	if h.Kernel != "" {
		field("kernel", h.Kernel)
	}
	if h.Uptime > 0 {
		field("uptime", duration(h.Uptime))
	}
	if h.LoadOK {
		field("load", fmt.Sprintf("%.2f %.2f %.2f (1/5/15 min, %d vCPU)", h.Load[0], h.Load[1], h.Load[2], h.CPUs))
		if h.Load[1] > float64(2*h.CPUs) {
			warn = append(warn, fmt.Sprintf("5-minute load %.1f is over twice the vCPU count", h.Load[1]))
		}
	} else {
		field("cpus", strconv.Itoa(h.CPUs))
	}
	if h.MemTotal > 0 {
		memory, warning := h.memoryStatus()
		field("memory", memory)
		if warning != "" {
			warn = append(warn, warning)
		}
		if h.SwapTotal > 0 {
			used := h.SwapTotal - h.SwapFree
			field("swap", fmt.Sprintf("%sB used of %sB", humanSize(used), humanSize(h.SwapTotal)))
		} else {
			field("swap", "none")
		}
	}
	if h.DiskTotal > 0 {
		field("disk /", fmt.Sprintf("%sB free of %sB (%.0f%% used)", humanSize(h.DiskFree), humanSize(h.DiskTotal), h.DiskUsedPercent))
		if h.DiskUsedPercent >= 90 {
			warn = append(warn, fmt.Sprintf("/ is %.0f%% full", h.DiskUsedPercent))
		}
	}
	clock := false
	if systemd() {
		if out, err := output(ctx, runOpts{Timeout: 10 * time.Second}, "systemctl", "--failed", "--no-legend", "--plain", "--no-pager"); err == nil {
			var failed []string
			for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
				if f := strings.Fields(l); len(f) > 0 {
					failed = append(failed, f[0])
				}
			}
			if len(failed) == 0 {
				field("units", "no failed systemd units")
			} else {
				field("units", "failed: "+strings.Join(failed, ", "))
				warn = append(warn, fmt.Sprintf("%d failed systemd unit(s)", len(failed)))
			}
		}
		if out, err := output(ctx, runOpts{Timeout: 5 * time.Second}, "timedatectl", "show", "-p", "NTPSynchronized", "--value"); err == nil {
			synced := strings.TrimSpace(out) == "yes"
			field("clock", fmt.Sprintf("%s, NTP synchronized: %v", time.Now().UTC().Format(time.RFC3339), synced))
			clock = true
			if !synced {
				warn = append(warn, "clock is not NTP-synchronized")
			}
		}
	}
	if !clock {
		field("clock", time.Now().UTC().Format(time.RFC3339))
	}
	field("user", fmt.Sprintf("%s (uid %s), sudo: %s", h.User, h.UID, h.Sudo))
	field("server", fmt.Sprintf("%s, pid %d, up %s", version.String(), os.Getpid(), duration(time.Since(started))))

	// Stateful and stateless transports can share the same directory.
	n, err := r.sessions.openCount()
	if err != nil {
		field("sessions", "unknown")
	} else {
		field("sessions", fmt.Sprintf("%d open", n))
	}
	if store, ok := r.cfg.Audit.(ActivityStore); ok {
		query, cancel := context.WithTimeout(ctx, 3*time.Second)
		activity, err := store.Activity(query)
		cancel()
		if err != nil {
			field("MCP work", "unknown")
		} else {
			v := fmt.Sprintf("active calls=%d, execution processes=%d, active sessions=%d", activity.Calls, activity.Processes, activity.Sessions)
			if activity.Unverified != 0 {
				v += fmt.Sprintf(", unverified calls=%d", activity.Unverified)
			}
			field("MCP work", v)
		}
	} else {
		field("MCP work", "unavailable (no activity store)")
	}

	query, cancel := context.WithTimeout(ctx, 3*time.Second)
	running, unknown, err := r.jobs.activity(query)
	cancel()
	if err != nil {
		field("jobs", "unknown")
	} else {
		v := fmt.Sprintf("%d running", running)
		if unknown != 0 {
			v += fmt.Sprintf(", %d unverified", unknown)
		}
		field("jobs", v)
	}

	status := "status: ok\n"
	if len(warn) > 0 {
		status = "status: WARNING - " + strings.Join(warn, "; ") + "\n"
	}
	return status + strings.TrimRight(b.String(), "\n"), nil
}

// systemd reports whether systemd is the init system.
func systemd() bool {
	_, err := os.Stat("/run/systemd/system")
	return err == nil && have("systemctl")
}

type proc struct {
	pid, ppid      int
	user           string
	cpu, mem       float64
	rss            int64 // KiB
	elapsed, args  string
	elapsedSeconds int64
}

func (r *registry) addProcesses() {
	addJobTool(r, &mcp.Tool{
		Name:  "list_processes",
		Title: "List processes",
		Description: "List running processes (from ps) with PID, parent, user, CPU and memory use, resident " +
			"size, elapsed time and command line, sorted by CPU by default. Filter by user or command text.",
	}, false, r.listProcesses)
}

func (r *registry) listProcesses(ctx context.Context, in procIn) (string, error) {
	if runtime.GOOS == "windows" {
		return "", fmt.Errorf("list_processes needs ps, which Windows does not have")
	}
	userCol := "user="
	if runtime.GOOS == "linux" {
		userCol = "user:32=" // procps truncates names at 8 characters otherwise
	}
	o := runOpts{Timeout: 30 * time.Second, Max: 64 << 20}
	out, err := output(ctx, o, "ps", "-eo", "pid=,ppid=,"+userCol+",pcpu=,pmem=,rss=,etime=,args=")
	basic := false // BusyBox ps: no %CPU, %MEM or elapsed time
	if err != nil && runtime.GOOS == "linux" {
		// BusyBox ps (Alpine) rejects user:32 and, depending on its build,
		// pcpu, pmem and etime. Fall back to the columns every ps has.
		if b, berr := output(ctx, o, "ps", "-eo", "pid=,ppid=,user=,rss=,args="); berr == nil {
			out, err, basic = b, nil, true
		}
	}
	if err != nil {
		return "", err
	}
	var procs []proc
	filter := strings.ToLower(in.Filter)
	for _, line := range strings.Split(out, "\n") {
		var p proc
		if basic {
			f, rest := fieldsN(line, 4)
			if len(f) < 4 {
				continue
			}
			p = proc{user: f[2], elapsed: "-", args: rest, rss: rssKiB(f[3])}
			p.pid, _ = strconv.Atoi(f[0])
			p.ppid, _ = strconv.Atoi(f[1])
		} else {
			f, rest := fieldsN(line, 7)
			if len(f) < 7 {
				continue
			}
			p = proc{user: f[2], elapsed: f[6], args: rest}
			p.pid, _ = strconv.Atoi(f[0])
			p.ppid, _ = strconv.Atoi(f[1])
			p.cpu, _ = strconv.ParseFloat(f[3], 64)
			p.mem, _ = strconv.ParseFloat(f[4], 64)
			p.rss = rssKiB(f[5])
			p.elapsedSeconds = etimeSeconds(f[6])
		}
		if filter != "" && !strings.Contains(strings.ToLower(p.user+" "+p.args), filter) {
			continue
		}
		procs = append(procs, p)
	}
	key := in.Sort
	if key == "" {
		key = "cpu"
	}
	less := map[string]func(a, b proc) bool{
		"cpu":  func(a, b proc) bool { return a.cpu > b.cpu || a.cpu == b.cpu && a.rss > b.rss },
		"mem":  func(a, b proc) bool { return a.rss > b.rss },
		"pid":  func(a, b proc) bool { return a.pid < b.pid },
		"time": func(a, b proc) bool { return a.elapsedSeconds > b.elapsedSeconds },
	}[key]
	if less == nil {
		return "", fmt.Errorf("sort must be cpu, mem, pid or time, not %q", in.Sort)
	}
	sort.SliceStable(procs, func(i, j int) bool { return less(procs[i], procs[j]) })
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	total := len(procs)
	procs = procs[:min(limit, total)]

	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PID\tPPID\tUSER\t%CPU\t%MEM\tRSS\tELAPSED\tCOMMAND")
	for _, p := range procs {
		cpu, mem := fmt.Sprintf("%.1f", p.cpu), fmt.Sprintf("%.1f", p.mem)
		if basic {
			cpu, mem = "-", "-"
		}
		fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", p.pid, p.ppid, p.user, cpu, mem, humanSize(p.rss*1024), p.elapsed, clipLine(p.args, 200))
	}
	tw.Flush()
	fmt.Fprintf(&b, "[%d of %d processes, sorted by %s", len(procs), total, key)
	if in.Filter != "" {
		fmt.Fprintf(&b, ", matching %q", in.Filter)
	}
	if basic {
		b.WriteString("; this ps (BusyBox) shows no CPU, memory share or elapsed time")
	}
	b.WriteString("]")
	return b.String(), nil
}

// fieldsN splits the first n whitespace-separated fields off s and returns
// them with the remainder (trimmed).
func fieldsN(s string, n int) ([]string, string) {
	var f []string
	s = strings.TrimSpace(s)
	for len(f) < n && s != "" {
		i := strings.IndexAny(s, " \t")
		if i < 0 {
			f = append(f, s)
			return f, ""
		}
		f = append(f, s[:i])
		s = strings.TrimLeft(s[i:], " \t")
	}
	return f, s
}

// rssKiB parses a resident size in KiB. BusyBox ps prints larger sizes with
// a unit suffix (16m, 2g).
func rssKiB(s string) int64 {
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<10, strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<20, strings.TrimSuffix(s, "g")
	case strings.HasSuffix(s, "t"):
		mult, s = 1<<30, strings.TrimSuffix(s, "t")
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n * mult
}

// etimeSeconds parses ps's [[dd-]hh:]mm:ss elapsed time.
func etimeSeconds(s string) int64 {
	var days int64
	if d, rest, ok := strings.Cut(s, "-"); ok {
		days, _ = strconv.ParseInt(d, 10, 64)
		s = rest
	}
	var secs int64
	for _, part := range strings.Split(s, ":") {
		n, _ := strconv.ParseInt(part, 10, 64)
		secs = secs*60 + n
	}
	return days*86400 + secs
}
