package tools

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type packagesIn struct {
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
		// Status "ii " is installed; rc and friends are removed or half-installed.
		if len(f) != 3 || !strings.HasPrefix(f[0], "ii") {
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

func tabPair(l string) (pkg, bool) {
	name, ver, ok := strings.Cut(l, "\t")
	return pkg{name, ver}, ok && name != ""
}

func spacePair(l string) (pkg, bool) {
	name, ver, _ := strings.Cut(strings.TrimSpace(l), " ")
	return pkg{name, ver}, name != ""
}

func (r *registry) addPackages() {
	add(r, &mcp.Tool{
		Name:  "list_packages",
		Title: "Installed packages",
		Description: "List installed packages and their versions from the system package manager (dpkg, " +
			"rpm, pacman, apk or Homebrew, whichever is present). Filter by name to check whether a tool " +
			"is installed.",
	}, false, r.listPackages)
}

func (r *registry) listPackages(ctx context.Context, in packagesIn) (string, error) {
	var pm *packageManager
	for i := range packageManagers {
		if have(packageManagers[i].name) {
			pm = &packageManagers[i]
			break
		}
	}
	if pm == nil {
		return "", errors.New("no supported package manager (dpkg, rpm, pacman, apk, brew) found")
	}
	out, err := output(ctx, runOpts{Timeout: 60 * time.Second, Max: 256 << 20}, pm.name, pm.args...)
	if err != nil {
		return "", err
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
