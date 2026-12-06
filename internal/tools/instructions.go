package tools

import (
	"slices"
	"strings"
)

// Instructions is the default text that tells the model about the host,
// sent to MCP clients in the initialize response. extra, if set, is
// appended (site notes such as neighbouring services).
func Instructions(h Host, cfg Config, extra string) string {
	cfg = cfg.withDefaults()
	var b strings.Builder
	b.WriteString("Tools that run on " + h.Summary() + ". ")
	if cfg.ReadOnly || slices.Contains(cfg.Disabled, "bash") {
		b.WriteString("This server is read-only: there is no shell, and files cannot be written. ")
	} else {
		b.WriteString("Each bash call is a fresh non-interactive `" + strings.Join(cfg.Shell, " ") +
			"`; state like cd or exported variables does not persist between calls, so chain with && or pass cwd. ")
	}
	b.WriteString("Relative paths are resolved against " + h.Home + ". " +
		"Prefer the dedicated tools (guest_health, read_file, edit_file, search_text, journal, service_status, ...) " +
		"over the shell when one fits; their output is shorter and structured.")
	if extra = strings.TrimSpace(extra); extra != "" {
		b.WriteString("\n\n" + extra)
	}
	return b.String()
}
