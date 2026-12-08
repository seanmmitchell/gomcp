package tools

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
)

// Each wait has its own position in the append-only job log. The unfinished
// line is kept across reads so split writes, including terminal escapes,
// are matched as the caller would see them through job_output.
type jobLogWait struct {
	path     string
	pattern  *regexp.Regexp
	file     os.FileInfo
	offset   int64
	line     []byte
	skipLine bool
}

func (m *jobManager) waitForPattern(j jobMeta, pattern *regexp.Regexp, existing bool) (waitCheck, string, error) {
	t := &jobLogWait{path: m.path(j.ID, ".log"), pattern: pattern}
	if !existing {
		f, st, err := openRegular(t.path, os.O_RDONLY, 0)
		if err == nil {
			defer f.Close()
			t.file, t.offset = st, st.Size()
			if t.offset > 0 {
				var last [1]byte
				if _, err := f.ReadAt(last[:], t.offset-1); err != nil {
					return nil, "", err
				}
				t.skipLine = last[0] != '\n'
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, "", err
		}
	}

	return func(ctx context.Context) (bool, string, error) {
		st := m.state(ctx, j)
		ended := !st.Running && !st.Unknown
		if ended && j.Backend == "tmux" {
			m.settleLog(ctx, j)
		}
		match, seen, err := t.check(ctx)
		if ctx.Err() != nil {
			return false, "", nil // waitFor reports the timeout or cancellation
		}
		if match || err != nil {
			return match, seen, err
		}
		state := fmt.Sprintf("job %d %s", j.ID, st.Text)
		if ended {
			return false, "", fmt.Errorf("%s without matching %q", state, pattern)
		}
		return false, state, nil
	}, fmt.Sprintf("job %d output matching %q", j.ID, pattern), nil
}

func (t *jobLogWait) check(ctx context.Context) (bool, string, error) {
	f, st, err := openRegularCtx(ctx, t.path, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, "", nil // tmux may still be creating the output file
	}
	if err != nil {
		return false, "", err
	}
	defer f.Close()
	if st.Size() < t.offset || (t.file != nil && !os.SameFile(t.file, st)) {
		t.offset, t.line, t.skipLine = 0, nil, false
	}
	t.file = st
	if st.Size() == t.offset {
		return false, "", nil
	}

	// Scan every new byte, including old matches far from the end of a big
	// log. A snapshot of its size bounds each check even for a busy writer.
	r := bufio.NewReader(ctxReader{ctx, io.NewSectionReader(f, t.offset, st.Size()-t.offset)})
	for {
		chunk, err := r.ReadSlice('\n')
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
		if complete || err == io.EOF {
			if !t.skipLine && (complete || len(t.line) != 0) {
				line := cleanTerminal(t.line)
				if (complete || line != "") && t.pattern.MatchString(line) {
					return true, "matched: " + clipLine(line, 300), nil
				}
			}
			if complete {
				t.line, t.skipLine = t.line[:0], false
			}
		}
		switch err {
		case nil, bufio.ErrBufferFull:
		case io.EOF:
			return false, "", nil
		default:
			return false, "", err
		}
	}
}
