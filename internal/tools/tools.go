// Package tools implements the gomcp tool set: a shell, file tools and
// read-only views of the host (health, processes, services, the journal,
// the network and installed packages).
//
// Tools run as the user the server runs as. Paths may start with ~ and
// relative paths are resolved against that user's home directory. Every
// tool returns plain text, clipped to Config.MaxOutput bytes, so the result
// reads well in any MCP client.
package tools

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Config controls the tool set.
type Config struct {
	// MaxOutput is the most bytes of text a tool returns; longer output is
	// elided from the middle. Default 100000.
	MaxOutput int
	// DefaultTimeout and MaxTimeout bound the bash tool. Defaults 5m and 1h.
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	// Shell is the command the bash tool runs the command string with, e.g.
	// ["bash", "-lc"]. Empty picks bash -lc, else sh -c (PowerShell on
	// Windows without bash).
	Shell []string
	// ReadOnly disables the tools that change the host: bash, write_file
	// and edit_file.
	ReadOnly bool
	// Disabled names tools to leave out.
	Disabled []string
	// Sudo runs the privileged read-only helpers (journalctl, systemctl
	// status, ss) through `sudo -n` when the server is not root, so they see
	// every unit, log and socket owner. Needs passwordless sudo.
	Sudo bool
	// Logger receives one line per tool call. Nil discards.
	Logger *slog.Logger
}

func (c Config) withDefaults() Config {
	if c.MaxOutput <= 0 {
		c.MaxOutput = 100_000
	}
	if c.DefaultTimeout <= 0 {
		c.DefaultTimeout = 5 * time.Minute
	}
	if c.MaxTimeout <= 0 {
		c.MaxTimeout = time.Hour
	}
	if c.DefaultTimeout > c.MaxTimeout {
		c.DefaultTimeout = c.MaxTimeout
	}
	if len(c.Shell) == 0 {
		c.Shell = defaultShell()
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	return c
}

// Info describes one tool of the set.
type Info struct {
	Name     string
	Title    string
	Mutating bool // changes the host (bash, write_file, edit_file)
	Enabled  bool
}

// Mutating lists the tools --read-only turns off.
var Mutating = []string{"bash", "write_file", "edit_file"}

// Names lists every tool in the order they are registered.
var Names = []string{
	"guest_health", "bash", "read_file", "write_file", "edit_file",
	"list_directory", "file_info", "find_files", "search_text",
	"list_processes", "service_status", "journal", "network_info", "list_packages",
}

// Register adds the enabled tools to s and returns their names. It fails on
// an unknown name in cfg.Disabled.
func Register(s *mcp.Server, cfg Config) ([]string, error) {
	for _, d := range cfg.Disabled {
		if !slices.Contains(Names, d) {
			return nil, fmt.Errorf("unknown tool %q (tools: %s)", d, strings.Join(Names, ", "))
		}
	}
	r := &registry{server: s, cfg: cfg.withDefaults()}
	r.addAll()
	var names []string
	for _, i := range r.infos {
		if i.Enabled {
			names = append(names, i.Name)
		}
	}
	return names, nil
}

// List describes every tool and whether cfg enables it.
func List(cfg Config) []Info {
	r := &registry{cfg: cfg.withDefaults()}
	r.addAll()
	return r.infos
}

type registry struct {
	server *mcp.Server // nil when only listing
	cfg    Config
	infos  []Info
}

func (r *registry) addAll() {
	r.addHealth()
	r.addBash()
	r.addFiles()
	r.addSearch()
	r.addProcesses()
	r.addServices()
	r.addNetwork()
	r.addPackages()
	sort.SliceStable(r.infos, func(a, b int) bool {
		return slices.Index(Names, r.infos[a].Name) < slices.Index(Names, r.infos[b].Name)
	})
}

func (r *registry) enabled(name string, mutating bool) bool {
	if mutating && r.cfg.ReadOnly {
		return false
	}
	return !slices.Contains(r.cfg.Disabled, name)
}

// add registers one tool whose handler returns text. A returned error
// becomes a tool error result (isError) carrying the message.
func add[In any](r *registry, t *mcp.Tool, mutating bool, fn func(context.Context, In) (string, error)) {
	on := r.enabled(t.Name, mutating)
	r.infos = append(r.infos, Info{Name: t.Name, Title: t.Title, Mutating: mutating, Enabled: on})
	if r.server == nil || !on {
		return
	}
	if t.Annotations == nil {
		t.Annotations = &mcp.ToolAnnotations{Title: t.Title, ReadOnlyHint: !mutating, OpenWorldHint: ptr(false)}
		if mutating {
			t.Annotations.DestructiveHint = ptr(true)
		}
	}
	log, max := r.cfg.Logger, r.cfg.MaxOutput
	mcp.AddTool(r.server, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		start := time.Now()
		out, err := fn(ctx, in)
		args := ""
		if req != nil && req.Params != nil {
			args = clip(string(req.Params.Arguments), 512)
		}
		if err != nil {
			log.Warn("tool call failed", "tool", t.Name, "args", args, "duration", time.Since(start).Round(time.Millisecond), "error", err)
			return nil, nil, err
		}
		log.Info("tool call", "tool", t.Name, "args", args, "duration", time.Since(start).Round(time.Millisecond), "bytes", len(out))
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: clip(out, max)}}}, nil, nil
	})
}

func ptr[T any](v T) *T { return &v }
