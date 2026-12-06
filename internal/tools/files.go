package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aymanbagabas/go-udiff"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxEditSize bounds files edit_file loads into memory.
const maxEditSize = 64 << 20

type readIn struct {
	Path   string `json:"path" jsonschema:"file path (~ and paths relative to the home directory are allowed)"`
	Offset int    `json:"offset,omitempty" jsonschema:"first line to return, counted from 1 (default 1)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"most lines to return (default 2000)"`
}

type writeIn struct {
	Path    string `json:"path" jsonschema:"file path; missing parent directories are created"`
	Content string `json:"content" jsonschema:"the text to write"`
	Append  bool   `json:"append,omitempty" jsonschema:"append to the file instead of replacing its contents"`
	Mode    string `json:"mode,omitempty" jsonschema:"octal permissions, e.g. 0600 (default 0644 for a new file; an existing file keeps its mode unless set)"`
}

type editIn struct {
	Path       string `json:"path" jsonschema:"file to edit"`
	OldText    string `json:"old_text" jsonschema:"exact text to replace, including whitespace and indentation; must occur exactly once unless replace_all is set"`
	NewText    string `json:"new_text" jsonschema:"replacement text (empty deletes old_text)"`
	ReplaceAll bool   `json:"replace_all,omitempty" jsonschema:"replace every occurrence"`
	DryRun     bool   `json:"dry_run,omitempty" jsonschema:"show the diff without changing the file"`
}

type listIn struct {
	Path  string `json:"path,omitempty" jsonschema:"directory (default: the home directory)"`
	All   bool   `json:"all,omitempty" jsonschema:"include hidden entries (names starting with a dot)"`
	Limit int    `json:"limit,omitempty" jsonschema:"most entries to return (default 1000)"`
}

type infoIn struct {
	Path string `json:"path" jsonschema:"file, directory or link to describe"`
}

func (r *registry) addFiles() {
	add(r, &mcp.Tool{
		Name:  "read_file",
		Title: "Read a text file",
		Description: "Read a text file, a range of lines at a time (offset/limit). The result ends with a note " +
			"giving the next offset when more lines remain. Binary files are refused: use file_info, or bash " +
			"with xxd. Root-only files need `sudo cat` through bash.",
	}, false, r.readFile)

	add(r, &mcp.Tool{
		Name:  "write_file",
		Title: "Write a file",
		Description: "Write text to a file, replacing its contents (or appending), and create missing parent " +
			"directories. For a small change to an existing file use edit_file instead.",
	}, true, r.writeFile)

	add(r, &mcp.Tool{
		Name:  "edit_file",
		Title: "Edit a file",
		Description: "Replace exact text in a file and return a unified diff of the change. old_text must " +
			"match the file exactly (whitespace included) and occur exactly once, unless replace_all is set; " +
			"read the file first. Set dry_run to preview the diff without writing. The file keeps its " +
			"permissions. Files with CRLF line endings match old_text written with LF.",
	}, true, r.editFile)

	add(r, &mcp.Tool{
		Name:  "list_directory",
		Title: "List a directory",
		Description: "List a directory's entries with type and permissions, size, modification time and " +
			"symlink targets, sorted by name. Directories end in /.",
	}, false, r.listDirectory)

	add(r, &mcp.Tool{
		Name:  "file_info",
		Title: "Describe a file",
		Description: "Describe a path without reading it whole: type, size, permissions, owner, modification " +
			"time, symlink target, and for files whether they are text (with a line count) or binary " +
			"(with a guessed content type).",
	}, false, r.fileInfo)
}

func (r *registry) readFile(ctx context.Context, in readIn) (string, error) {
	path := expandPath(in.Path)
	if err := checkReadable(path); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", pathErr(err)
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64<<10)
	if head, _ := br.Peek(8000); bytes.IndexByte(head, 0) >= 0 {
		return "", fmt.Errorf("%s looks binary: use file_info, or bash (xxd, strings)", path)
	}
	offset, limit := max(in.Offset, 1), in.Limit
	if limit <= 0 {
		limit = 2000
	}
	budget := r.cfg.MaxOutput - 200 // room for the footer

	var out strings.Builder
	n, last, full := 0, 0, false // lines seen, last line returned, budget exhausted
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		line, cut, err := readLine(br, budget)
		if len(line) == 0 && err != nil {
			if err != io.EOF {
				return "", err
			}
			break
		}
		n++
		if n >= offset && n < offset+limit && !full {
			text := strings.TrimRight(string(line), "\r\n")
			if cut {
				text += " …[line truncated]"
			}
			if out.Len()+len(text)+1 > budget && last > 0 {
				full = true
			} else {
				out.WriteString(strings.ToValidUTF8(text, "�"))
				out.WriteByte('\n')
				last = n
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if full || n >= offset+limit-1 {
			// Count the remaining lines without keeping them.
			rest, err := countLines(ctx, br)
			if err != nil {
				return "", err
			}
			n += rest
			break
		}
	}

	switch {
	case n == 0:
		return "(empty file)", nil
	case last == 0:
		return "", fmt.Errorf("offset %d is past the end of %s (%d lines)", offset, path, n)
	case offset > 1 || last < n:
		fmt.Fprintf(&out, "[lines %d-%d of %d", offset, last, n)
		if last < n {
			fmt.Fprintf(&out, "; next offset %d", last+1)
		}
		out.WriteString("]")
	}
	return out.String(), nil
}

// checkReadable refuses what read_file cannot read: a directory, and
// anything that is not a regular file. Opening a named pipe blocks until a
// writer comes, and nothing (not even cancelling the call) ends that wait.
func checkReadable(path string) error {
	st, err := os.Stat(path)
	switch {
	case err != nil:
		return pathErr(err)
	case st.IsDir():
		return fmt.Errorf("%s is a directory: use list_directory", path)
	case !st.Mode().IsRegular():
		return fmt.Errorf("%s is a %s, not a regular file: use bash to read it", path, fileType(st.Mode()))
	}
	return nil
}

// readLine reads one line (with its newline) of at most max bytes; the rest
// of a longer line is discarded and cut is set.
func readLine(r *bufio.Reader, max int) (line []byte, cut bool, err error) {
	for {
		chunk, err := r.ReadSlice('\n')
		if room := max - len(line); len(chunk) > room {
			if room > 0 {
				line = append(line, chunk[:room]...)
			}
			cut = true
		} else {
			line = append(line, chunk...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return line, cut, err
	}
}

// countLines counts the lines left in r (a final line without a newline
// counts too).
func countLines(ctx context.Context, r io.Reader) (int, error) {
	buf := make([]byte, 256<<10)
	n, last := 0, byte('\n')
	for {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		k, err := r.Read(buf)
		if k > 0 {
			n += bytes.Count(buf[:k], []byte{'\n'})
			last = buf[k-1]
		}
		if err == io.EOF {
			if last != '\n' {
				n++
			}
			return n, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

func (r *registry) writeFile(_ context.Context, in writeIn) (string, error) {
	if in.Path == "" {
		return "", errors.New("path is required")
	}
	path := expandPath(in.Path)
	perm := fs.FileMode(0o644)
	if in.Mode != "" {
		m, err := strconv.ParseUint(in.Mode, 8, 32)
		if err != nil || m > 0o7777 {
			return "", fmt.Errorf("mode %q is not octal permissions such as 0644", in.Mode)
		}
		perm = octalMode(m)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", pathErr(err)
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	verb := "wrote"
	if in.Append {
		flags = os.O_WRONLY | os.O_CREATE | os.O_APPEND
		verb = "appended"
	}
	f, err := os.OpenFile(path, flags, perm)
	if err != nil {
		return "", pathErr(err)
	}
	if _, err := f.WriteString(in.Content); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if in.Mode != "" {
		if err := os.Chmod(path, perm); err != nil {
			return "", pathErr(err)
		}
	}
	return fmt.Sprintf("%s %d bytes to %s", verb, len(in.Content), path), nil
}

func (r *registry) editFile(_ context.Context, in editIn) (string, error) {
	path := expandPath(in.Path)
	if in.OldText == "" {
		return "", errors.New("old_text is empty: use write_file to create or overwrite a file")
	}
	if in.OldText == in.NewText {
		return "", errors.New("old_text and new_text are the same")
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", pathErr(err)
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	if st.Size() > maxEditSize {
		return "", fmt.Errorf("%s is %s; edit_file handles files up to %s (use bash with sed)", path, humanSize(st.Size()), humanSize(maxEditSize))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", pathErr(err)
	}
	text := string(data)
	old, repl := in.OldText, in.NewText
	count := strings.Count(text, old)
	crlf := strings.Contains(text, "\r\n")
	if count == 0 && crlf && !strings.Contains(old, "\r\n") {
		// The file has CRLF line endings, the client sent LF.
		old = strings.ReplaceAll(old, "\n", "\r\n")
		count = strings.Count(text, old)
	}
	if crlf && strings.Count(text, "\n") == strings.Count(text, "\r\n") || old != in.OldText {
		// New lines in a CRLF file end in CRLF too, however old_text
		// matched (a one-line anchor matches without conversion).
		repl = strings.ReplaceAll(strings.ReplaceAll(repl, "\r\n", "\n"), "\n", "\r\n")
	}
	switch {
	case count == 0:
		return "", fmt.Errorf("old_text was not found in %s (it must match exactly, whitespace included; read the file again)", path)
	case count > 1 && !in.ReplaceAll:
		return "", fmt.Errorf("old_text occurs %d times in %s: include more surrounding text to make it unique, or set replace_all", count, path)
	}
	line := strings.Count(text[:strings.Index(text, old)], "\n") + 1
	edited := strings.Replace(text, old, repl, 1)
	if in.ReplaceAll {
		edited = strings.ReplaceAll(text, old, repl)
	}
	verb := "replaced"
	if in.DryRun {
		verb = "dry run, nothing written: would replace"
	} else if err := os.WriteFile(path, []byte(edited), st.Mode().Perm()); err != nil {
		// WriteFile truncates the existing file, which keeps its mode and owner.
		return "", pathErr(err)
	}
	summary := fmt.Sprintf("%s 1 occurrence in %s (line %d)", verb, path, line)
	if count > 1 {
		summary = fmt.Sprintf("%s %d occurrences in %s (first at line %d)", verb, count, path, line)
	}
	return summary + "\n\n" + unifiedDiff(path, text, edited, r.cfg.MaxOutput/2), nil
}

// unifiedDiff renders the change from before to after as a unified diff
// with three lines of context, clipped to max bytes. CRLF is shown as LF.
func unifiedDiff(path, before, after string, max int) string {
	before = strings.ReplaceAll(before, "\r\n", "\n")
	after = strings.ReplaceAll(after, "\r\n", "\n")
	p := filepath.ToSlash(path)
	d := udiff.Unified("a/"+strings.TrimPrefix(p, "/"), "b/"+strings.TrimPrefix(p, "/"), before, after)
	if d == "" {
		return "(no textual change)"
	}
	return clip(strings.TrimRight(d, "\n"), max)
}

func (r *registry) listDirectory(ctx context.Context, in listIn) (string, error) {
	path := expandPath(in.Path)
	entries, err := os.ReadDir(path)
	if err != nil {
		return "", pathErr(err)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 1000
	}
	var b strings.Builder
	shown, hidden := 0, 0
	for _, e := range entries {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !in.All && strings.HasPrefix(e.Name(), ".") {
			hidden++
			continue
		}
		if shown == limit {
			shown++ // marks "more"
			break
		}
		shown++
		info, err := e.Info()
		if err != nil {
			fmt.Fprintf(&b, "?          %8s  %16s  %s\n", "?", "?", e.Name())
			continue
		}
		name := e.Name()
		switch {
		case info.IsDir():
			name += "/"
		case info.Mode()&fs.ModeSymlink != 0:
			if t, err := os.Readlink(filepath.Join(path, e.Name())); err == nil {
				name += " -> " + t
			}
		}
		fmt.Fprintf(&b, "%s %8s  %s  %s\n", info.Mode().String(), humanSize(info.Size()), info.ModTime().Format("2006-01-02 15:04"), name)
	}
	header := fmt.Sprintf("%s: %d entries", path, len(entries))
	if hidden > 0 {
		header += fmt.Sprintf(" (%d hidden not shown; set all to include them)", hidden)
	}
	if shown > limit {
		header += fmt.Sprintf(" (showing the first %d; raise limit for more)", limit)
	}
	if len(entries) == 0 {
		return header, nil
	}
	return header + "\n" + b.String(), nil
}

func (r *registry) fileInfo(ctx context.Context, in infoIn) (string, error) {
	path := expandPath(in.Path)
	st, err := os.Lstat(path)
	if err != nil {
		return "", pathErr(err)
	}
	var b strings.Builder
	field := func(k, v string) { fmt.Fprintf(&b, "%-9s %s\n", k+":", v) }
	field("path", path)
	field("type", fileType(st.Mode()))
	if st.Mode()&fs.ModeSymlink != 0 {
		t, _ := os.Readlink(path)
		field("target", t)
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			field("resolves", resolved)
			if s2, err := os.Stat(resolved); err == nil {
				st = s2
				field("type", fileType(s2.Mode())+" (target)")
			}
		} else {
			field("resolves", "broken link: "+err.Error())
		}
	}
	field("size", fmt.Sprintf("%s (%d bytes)", humanSize(st.Size()), st.Size()))
	field("mode", fmt.Sprintf("%s (%04o)", st.Mode().String(), st.Mode().Perm()|setBits(st.Mode())))
	if o := owner(st.Sys()); o != "" {
		field("owner", o)
	}
	field("modified", st.ModTime().Format(time.RFC3339)+" ("+ago(st.ModTime())+")")

	switch {
	case st.IsDir():
		if entries, err := os.ReadDir(path); err == nil {
			field("entries", strconv.Itoa(len(entries)))
		}
	case st.Mode().IsRegular():
		f, err := os.Open(path)
		if err != nil {
			field("content", "unreadable: "+pathErr(err).Error())
			break
		}
		defer f.Close()
		head := make([]byte, 8000)
		k, _ := io.ReadFull(f, head)
		head = head[:k]
		if k == 0 {
			field("content", "empty")
		} else if bytes.IndexByte(head, 0) >= 0 {
			field("content", "binary, "+http.DetectContentType(head))
		} else if st.Size() <= 256<<20 {
			_, _ = f.Seek(0, io.SeekStart)
			lines, err := countLines(ctx, f)
			if err == nil {
				field("content", fmt.Sprintf("text, %d lines", lines))
			}
		} else {
			field("content", "text")
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func fileType(m fs.FileMode) string {
	switch {
	case m.IsRegular():
		return "file"
	case m.IsDir():
		return "directory"
	case m&fs.ModeSymlink != 0:
		return "symlink"
	case m&fs.ModeNamedPipe != 0:
		return "named pipe"
	case m&fs.ModeSocket != 0:
		return "socket"
	case m&fs.ModeCharDevice != 0:
		return "character device"
	case m&fs.ModeDevice != 0:
		return "block device"
	}
	return "other"
}

// octalMode turns chmod-style octal permissions into a FileMode. Go keeps
// setuid, setgid and sticky in their own flags, not in 0o7000: os.Chmod
// drops those bits of a plain conversion.
func octalMode(m uint64) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	if m&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if m&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if m&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// setBits returns the setuid, setgid and sticky bits in octal positions.
func setBits(m fs.FileMode) fs.FileMode {
	var b fs.FileMode
	if m&fs.ModeSetuid != 0 {
		b |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		b |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		b |= 0o1000
	}
	return b
}
