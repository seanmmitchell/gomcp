package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Each wait has its own position in the append-only job log. The unfinished
// line is kept across reads so split writes, including terminal escapes,
// are matched as the caller would see them through job_output.
type jobLogWait struct {
	gap      *outputGap
	path     string
	pattern  *regexp.Regexp
	file     os.FileInfo
	offset   int64
	mark     []byte // bytes preceding offset, to detect a truncate and regrow between polls
	line     []byte
	skipLine bool
	pending  bool // the unterminated line grew since we last tried to match it
	tested   int  // raw bytes in that line when last matched against the pattern
}

func (m *jobManager) waitForPattern(j jobMeta, pattern *regexp.Regexp, existing bool) (waitCheck, string, error) {
	t := &jobLogWait{path: m.path(j.ID, ".log"), pattern: pattern, gap: j.Gap}
	if !existing {
		f, st, err := openRegular(t.path, os.O_RDONLY, 0)
		if err == nil {
			defer f.Close()
			t.file, t.offset = st, st.Size()
			if t.offset > 0 {
				t.mark = markAt(f, t.offset)
				if len(t.mark) == 0 {
					return nil, "", fmt.Errorf("cannot read the end of job %d's output to start the wait", j.ID)
				}
				t.skipLine = t.mark[len(t.mark)-1] != '\n'
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, "", err
		}
	}

	scope := ""
	if t.offset > 0 {
		scope = " (earlier output skipped; set existing: true to include it)"
	}
	expr := displayPattern(pattern.String())
	return func(ctx context.Context) (match bool, seen string, err error) {
		// The outer wait provides the last useful state and its timeout
		// or cancellation error if the status probe or scan was cut short.
		defer func() {
			if ctx.Err() != nil {
				match, seen, err = false, "", nil
			}
		}()
		// A historical marker is sufficient even when the job's process
		// or tmux server is no longer reachable.
		match, seen, err = t.check(ctx, false)
		if match || err != nil || ctx.Err() != nil {
			return match, seen, err
		}
		st := m.state(ctx, j)
		state := fmt.Sprintf("job %d %s", j.ID, st.Text)
		if st.Running || st.Unknown {
			return false, state + scope, nil
		}
		if j.Backend == "tmux" {
			m.settleLog(ctx, j)
		}
		// The writer may have appended its last line between our scan
		// and the exit record. An ended job's partial line is final too.
		match, seen, err = t.check(ctx, true)
		if match || err != nil || ctx.Err() != nil {
			return match, seen, err
		}
		return false, "", fmt.Errorf("%s without matching %s%s\nlast output: %s", state, expr, scope, t.lastOutput(ctx))
	}, fmt.Sprintf("job %d output matching %s", j.ID, expr), nil
}

// Include the end of the job log even when all output predates a new-only
// wait. Reading it for the diagnostic does not advance job_output's cursor.
func (t *jobLogWait) lastOutput(ctx context.Context) string {
	f, _, err := openRegularCtx(ctx, t.path, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "(none)"
	}
	if err != nil {
		return "(unavailable: " + err.Error() + ")"
	}
	defer f.Close()
	data, _, skipped, err := readOpen(f, 0, 512)
	if err != nil {
		return "(unavailable: " + err.Error() + ")"
	}
	s := strings.TrimRight(cleanTerminal(data), "\n")
	if skipped > 0 {
		return "…" + s
	}
	if s == "" {
		return "(no visible output)"
	}
	return s
}

func (t *jobLogWait) matchLine(complete bool) string {
	if t.skipLine || (!complete && len(t.line) == 0) {
		return ""
	}
	line := cleanTerminal(t.line)
	ending := ""
	if complete {
		ending = "\n"
		if len(t.line) > 0 && t.line[len(t.line)-1] == '\r' {
			ending = "\r\n"
		}
	}
	if (complete || line != "") && matchesLine(t.pattern, line+ending) {
		return "matched: " + clipLine(line, 300)
	}
	return ""
}

func (t *jobLogWait) checkPartial() (bool, string, error) {
	t.pending, t.tested = false, len(t.line)
	seen := t.matchLine(false)
	return seen != "", seen, nil
}

func (t *jobLogWait) check(ctx context.Context, final bool) (bool, string, error) {
	f, st, err := openRegularCtx(ctx, t.path, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, "", nil // tmux may still be creating the output file
	}
	if err != nil {
		return false, "", err
	}
	defer f.Close()
	if st.Size() < t.offset || (t.file != nil && !os.SameFile(t.file, st)) ||
		(t.mark != nil && !bytes.Equal(t.mark, markAt(f, t.offset))) {
		t.offset, t.mark, t.line = 0, nil, nil
		t.skipLine, t.pending, t.tested = false, false, 0
	}
	t.file = st
	if st.Size() == t.offset {
		if t.pending {
			return t.checkPartial()
		}
		return false, "", nil
	}

	// Scan every new byte, including old matches far from the end of a big
	// log. A snapshot of its size bounds each check even for a busy writer.
	r := bufio.NewReader(ctxReader{ctx, io.NewSectionReader(f, t.offset, st.Size()-t.offset)})
	for {
		chunk, err := r.ReadSlice('\n')
		if g := t.gap; g != nil && t.offset+int64(len(chunk)) > g.Start && (t.offset < g.End || t.offset == g.End && g.Partial) {
			t.skipLine = true
		}
		t.offset += int64(len(chunk))
		complete := err == nil // ReadSlice found a newline
		if complete {
			chunk = chunk[:len(chunk)-1]
		}
		if !t.skipLine && len(t.line)+len(chunk) <= tailRead {
			t.line = append(t.line, chunk...)
		} else {
			t.skipLine = true
			t.line = nil
		}
		if complete {
			if seen := t.matchLine(true); seen != "" {
				return true, seen, nil
			}
			t.line, t.skipLine, t.tested = t.line[:0], false, 0
		}
		switch err {
		case nil, bufio.ErrBufferFull:
		case io.EOF:
			t.mark = markAt(f, t.offset)
			t.pending = !t.skipLine && len(t.line) != 0
			// While a line keeps growing, check it first and at each doubling.
			// Rechecking its entire prefix on every append would be quadratic.
			// A quiet poll or the job's exit checks the final few bytes too.
			if t.pending && (final || len(t.line) >= 2*t.tested) {
				return t.checkPartial()
			}
			return false, "", nil
		default:
			return false, "", err
		}
	}
}

// Search the two intact spans separately. Matching across a gap, including
// matching the newlines in the omission notice, can manufacture a prompt.
func matchesJobWindow(re *regexp.Regexp, data []byte, offset int64, path string, gap *outputGap) bool {
	if gap == nil || offset+int64(len(data)) <= gap.Start || gap.pastCut(path, offset) {
		return re.MatchString(cleanTerminal(data))
	}
	if offset < gap.Start && re.MatchString(cleanTerminal(data[:gap.Start-offset])) {
		return true
	}
	if gap.End-offset >= int64(len(data)) {
		return false
	}
	data = data[max(0, gap.End-offset):]
	if gap.Partial {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return false
		}
		data = data[i+1:]
	}
	return len(data) > 0 && re.MatchString(cleanTerminal(data))
}

// When the cut line continued after handoff, the writer records its first
// newline separately. This keeps even a late offset read bounded.
func (g *outputGap) pastCut(path string, offset int64) bool {
	if !g.Partial {
		return offset >= g.End
	}
	if offset <= g.End {
		return false
	}
	b, err := os.ReadFile(path + ".gap")
	if err != nil {
		return false
	}
	end, err := strconv.ParseInt(string(b), 10, 64)
	return err == nil && end > g.End && offset >= end
}
