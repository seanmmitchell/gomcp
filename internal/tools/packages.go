package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type packagesIn struct {
	toolJobOptions
	Filter string `json:"filter,omitempty" jsonschema:"only packages whose name contains this text, or matches it as a glob when it has * or ? (case-insensitive)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"most packages to return (default 200)"`
}

type pkg struct{ name, version string }

// packageManager lists installed packages one way.
type packageManager struct {
	name  string
	args  []string
	parse func(line string) (pkg, bool)
}

var packageManagers = []packageManager{
	{"dpkg-query", []string{"-W", "-f=${db:Status-Abbrev}\t${binary:Package}\t${Version}\n"}, func(l string) (pkg, bool) {
		f := strings.Split(l, "\t")
		// The second letter of the status is the state: i is installed,
		// whatever the wanted selection before it (ii, hi held, ri marked
		// for removal). rc and friends are removed or half-installed.
		if len(f) != 3 || len(f[0]) < 2 || f[0][1] != 'i' {
			return pkg{}, false
		}
		return pkg{f[1], f[2]}, true
	}},
	{"rpm", []string{"-qa", "--qf", "%{NAME}\t%{VERSION}-%{RELEASE}.%{ARCH}\n"}, tabPair},
	{"pacman", []string{"-Q"}, spacePair},
	{"apk", []string{"info", "-v"}, func(l string) (pkg, bool) {
		// name-version-rN: the version starts at the second-to-last dash.
		l = strings.TrimSpace(l)
		i := strings.LastIndex(l, "-")
		if i <= 0 {
			return pkg{}, false
		}
		j := strings.LastIndex(l[:i], "-")
		if j <= 0 {
			return pkg{l, ""}, true
		}
		return pkg{l[:j], l[j+1:]}, true
	}},
	{"brew", []string{"list", "--versions"}, spacePair},
}

func countPackages(pm *packageManager, out string) int {
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if _, ok := pm.parse(l); ok {
			n++
		}
	}
	return n
}

func tabPair(l string) (pkg, bool) {
	name, ver, ok := strings.Cut(l, "\t")
	return pkg{name, ver}, ok && name != ""
}

func spacePair(l string) (pkg, bool) {
	name, ver, _ := strings.Cut(strings.TrimSpace(l), " ")
	return pkg{name, ver}, name != ""
}

func (r *registry) addPackages() {
	addJobTool(r, &mcp.Tool{
		Name:  "list_packages",
		Title: "Installed packages",
		Description: "List installed packages and their versions from the system package manager (dpkg, " +
			"rpm, pacman, apk or Homebrew, whichever is present). Filter by name to check whether a tool " +
			"is installed.",
	}, false, r.listPackages)
}

// nativePackageManager names the package manager that owns the system:
// Homebrew on macOS, on Linux the one /etc/os-release's ID or ID_LIKE
// implies. Empty if unknown.
func nativePackageManager() string {
	if runtime.GOOS == "darwin" {
		return "brew"
	}
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	var ids []string
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if ok && (k == "ID" || k == "ID_LIKE") {
			ids = append(ids, strings.Fields(strings.Trim(v, `"'`))...)
		}
	}
	byID := map[string]string{
		"debian": "dpkg-query", "ubuntu": "dpkg-query", "kali": "dpkg-query",
		"rhel": "rpm", "fedora": "rpm", "centos": "rpm", "suse": "rpm", "opensuse": "rpm", "amzn": "rpm", "mariner": "rpm", "azurelinux": "rpm",
		"arch": "pacman", "manjaro": "pacman",
		"alpine": "apk",
	}
	for _, id := range ids {
		if pm := byID[id]; pm != "" {
			return pm
		}
	}
	return ""
}

func (r *registry) listPackages(ctx context.Context, in packagesIn) (string, error) {
	// The system's own package manager first. Others can be installed as
	// ordinary packages (dpkg from Homebrew, rpm on Debian or Arch), with an
	// empty database: one that lists nothing gives way to the next.
	native := nativePackageManager()
	var order []*packageManager
	for i := range packageManagers {
		if packageManagers[i].name == native {
			order = append(order, &packageManagers[i])
		}
	}
	for i := range packageManagers {
		if packageManagers[i].name != native && have(packageManagers[i].name) {
			order = append(order, &packageManagers[i])
		}
	}
	var (
		pm      *packageManager
		out     string
		lastErr error
	)
	for _, c := range order {
		if !have(c.name) {
			continue
		}
		o, err := output(ctx, runOpts{Timeout: 60 * time.Second, Max: 256 << 20}, c.name, c.args...)
		if err != nil {
			lastErr = err
			continue
		}
		if pm == nil {
			pm, out = c, o // the first that works, if none lists anything
		}
		if countPackages(c, o) > 0 {
			pm, out = c, o
			break
		}
	}
	if pm == nil {
		if lastErr != nil {
			return "", lastErr
		}
		return "", errors.New("no supported package manager (dpkg, rpm, pacman, apk, brew) found")
	}
	filter := strings.ToLower(in.Filter)
	glob := strings.ContainsAny(filter, "*?[")
	if glob {
		if _, err := filepath.Match(filter, ""); err != nil {
			return "", fmt.Errorf("bad glob %q: %w", in.Filter, err)
		}
	}
	var all, matched []pkg
	for _, l := range strings.Split(out, "\n") {
		p, ok := pm.parse(l)
		if !ok {
			continue
		}
		all = append(all, p)
		name := strings.ToLower(p.name)
		switch {
		case filter == "":
		case glob:
			if ok, _ := filepath.Match(filter, name); !ok {
				continue
			}
		case !strings.Contains(name, filter):
			continue
		}
		matched = append(matched, p)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].name < matched[j].name })
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	}
	shown := matched[:min(limit, len(matched))]

	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, p := range shown {
		fmt.Fprintf(tw, "%s\t%s\n", p.name, p.version)
	}
	tw.Flush()
	summary := fmt.Sprintf("[%d packages installed (%s)", len(all), pm.name)
	if in.Filter != "" {
		summary += fmt.Sprintf(", %d match %q", len(matched), in.Filter)
	}
	if len(shown) < len(matched) {
		summary += fmt.Sprintf(", showing the first %d: filter or raise limit", len(shown))
	}
	return b.String() + summary + "]", nil
}
