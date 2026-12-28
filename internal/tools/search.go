package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxSearchFileSize: search_text skips larger files.
const maxSearchFileSize = 32 << 20

// maxSearchResults caps limit and max_results. The output limit usually
// stops a search first.
const maxSearchResults = 100_000

// resultBudget is how much of a tool's output a list of results may fill,
// leaving room for the summary after it.
func resultBudget(maxOutput int) int { return max(maxOutput-300, maxOutput/2) }

// pseudoFS are skipped when a walk passes through them: they are huge,
// synthetic or block on read.
var pseudoFS = map[string]bool{"/proc": true, "/sys": true, "/dev": true}

type findIn struct {
	toolJobOptions
	Path       string `json:"path,omitempty" jsonschema:"directory to search (default: the home directory)"`
	Name       string `json:"name,omitempty" jsonschema:"glob matched against each entry's base name, e.g. *.conf or id_*"`
	Type       string `json:"type,omitempty" jsonschema:"only entries of this type: file, dir or symlink"`
	MaxDepth   int    `json:"max_depth,omitempty" jsonschema:"how many directory levels below path to descend (default: unlimited)"`
	IgnoreCase bool   `json:"ignore_case,omitempty" jsonschema:"match name case-insensitively"`
	Limit      int    `json:"limit,omitempty" jsonschema:"most results to return (default 500, at most 100000)"`
}

type searchIn struct {
	toolJobOptions
	patternOptions
	Pattern    string `json:"pattern" jsonschema:"RE2 regular expression (or plain text with literal) to look for in each line"`
	Path       string `json:"path,omitempty" jsonschema:"file or directory to search (default: the home directory)"`
	Glob       string `json:"glob,omitempty" jsonschema:"only search files whose base name matches this glob, e.g. *.py"`
	IgnoreCase bool   `json:"ignore_case,omitempty" jsonschema:"match the content pattern case-insensitively. The filename glob stays case-sensitive"`
	Literal    bool   `json:"literal,omitempty" jsonschema:"treat pattern as plain text, not a regular expression"`
	MaxResults int    `json:"max_results,omitempty" jsonschema:"most matching lines to return (default 200, at most 100000)"`
}

func (r *registry) addSearch() {
	large := "read it with read_file, a range of lines at a time"
	if r.enabled("bash", true) {
		large = "use bash with grep"
	}
	addJobTool(r, &mcp.Tool{
		Name:  "find_files",
		Title: "Find files",
		Description: "Find files and directories under a path by name glob, type and depth, like find(1). " +
			"/proc, /sys and /dev are skipped. Unreadable directories are counted, not fatal. The list " +
			"stops at limit, or when it fills the output.",
	}, false, r.findFiles)

	addJobTool(r, &mcp.Tool{
		Name:  "search_text",
		Title: "Search file contents",
		Description: "Search the lines of a file, or of every text file under a directory, for a regular " +
			"expression, like grep -rn. Returns path:line: text, and stops at max_results or when the " +
			"matches fill the output. Binary files, files over 32 MiB and /proc, /sys and /dev are " +
			"skipped; a single file over 32 MiB is refused (" + large + ").",
	}, false, r.searchText)
}

// walk calls fn for every entry under root, depth 0 being root itself, in
// lexical order, without following symlinks. It skips the pseudo file
// systems and gomcp's private state (see privateState), and counts
// unreadable directories. With private state it opens each directory, and
// passes each entry to fn so that a file is opened (see openEntry), from
// the directory above it (see walkDir), and checks each directory before
// it reads it (checkOpenIn, with cleared).
func walk(ctx context.Context, root string, maxDepth int, private privateState, cleared map[string]bool, fn func(path string, d fs.DirEntry, depth int) error) (denied int, err error) {
	sep := string(filepath.Separator)
	base := strings.Count(strings.TrimRight(filepath.Clean(root), sep), sep)
	// WalkDir does not follow a root that is a symlink (/bin on merged-/usr
	// systems, /etc and /tmp on macOS). With a trailing separator the link
	// is resolved, and the paths still start with root as given.
	if fi, err := os.Lstat(root); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		if st, err := os.Stat(root); err == nil && st.IsDir() && !strings.HasSuffix(root, sep) {
			root += sep
		}
	}
	if len(private) > 0 {
		return walkChecked(ctx, root, maxDepth, private, cleared, fn)
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if path == root {
				return pathErr(err)
			}
			denied++
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		depth := strings.Count(path, string(filepath.Separator)) - base
		if path == root {
			depth = 0
		}
		if d.IsDir() && path != root && pseudoFS[path] {
			return fs.SkipDir
		}
		if err := fn(path, d, depth); err != nil {
			return err
		}
		if d.IsDir() && maxDepth > 0 && depth >= maxDepth {
			return fs.SkipDir
		}
		return nil
	})
	return denied, err
}

// A walkDir is a directory a walk with private state has open: file is the
// directory, open for reading, and open and openFile open the directory or
// the file name in it (at path) without following a link out of it.
type walkDir interface {
	file() *os.File
	open(name, path string) (walkDir, error)
	openFile(name, path string) (*os.File, error)
	Close() error
}

// walkEntry is an entry a walk with private state passes to fn, with the
// directory it is in, so that a file is opened from there (open).
type walkEntry struct {
	fs.DirEntry
	dir  walkDir
	path string
}

// openEntry is openRegular for reading for the file d at path that walk
// passed to fn: on a walk with private state it is opened from the
// directory the walk read, not by path, which a link that took that
// directory's place since could lead elsewhere.
func openEntry(path string, d fs.DirEntry) (*os.File, fs.FileInfo, error) {
	if e, ok := d.(walkEntry); ok {
		return e.open()
	}
	return openRegular(path, os.O_RDONLY, 0)
}

// open is openRegular for a file a walk found, opened for reading from
// the directory it is in.
func (e walkEntry) open() (*os.File, fs.FileInfo, error) {
	f, err := e.dir.openFile(e.Name(), e.path)
	if err != nil {
		return nil, nil, pathErr(err)
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s is a %s, not a regular file", e.path, fileType(st.Mode()))
	}
	if err != nil {
		f.Close()
		return nil, st, err
	}
	return f, st, nil
}

// walkChecked is walk with private state.
func walkChecked(ctx context.Context, root string, maxDepth int, private privateState, cleared map[string]bool, fn func(path string, d fs.DirEntry, depth int) error) (int, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return 0, pathErr(err)
	}
	d := fs.FileInfoToDirEntry(fi)
	if err := fn(root, d, 0); err != nil || !d.IsDir() {
		return 0, err
	}
	dir, err := openWalkDir(root)
	if err != nil {
		return 0, pathErr(err)
	}
	defer dir.Close()
	if cleared == nil {
		cleared = map[string]bool{}
	}
	w := walker{ctx: ctx, maxDepth: maxDepth, private: private, cleared: cleared, fn: fn}
	err = w.walk(dir, root, 0)
	return w.denied, err
}

// walker is the state of one walkChecked.
type walker struct {
	ctx      context.Context
	maxDepth int
	private  privateState
	cleared  map[string]bool
	fn       func(path string, d fs.DirEntry, depth int) error
	denied   int
}

// walk reads dir, the directory at path, and walks its entries.
func (w *walker) walk(dir walkDir, path string, depth int) error {
	f := dir.file()
	if err := w.private.checkOpenIn(f, w.cleared); err != nil {
		if depth == 0 {
			return err
		}
		// A lookup failure leaves the subtree unsearched. Only a confirmed
		// alias of private state should be silently omitted.
		if errors.Is(err, errUnverifiedPath) {
			w.denied++
		}
		return nil
	}
	entries, err := f.ReadDir(-1)
	if err != nil {
		if w.ctx.Err() != nil {
			return w.ctx.Err()
		}
		if depth == 0 {
			return pathErr(err)
		}
		w.denied++
		return nil
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, e := range entries {
		if w.ctx.Err() != nil {
			return w.ctx.Err()
		}
		p := filepath.Join(path, e.Name())
		if e.IsDir() && pseudoFS[p] || w.private.skip(p, e) {
			continue
		}
		if err := w.fn(p, walkEntry{e, dir, p}, depth+1); err != nil {
			return err
		}
		if !e.IsDir() || w.maxDepth > 0 && depth+1 >= w.maxDepth {
			continue
		}
		sub, err := dir.open(e.Name(), p)
		if err != nil {
			if w.ctx.Err() != nil {
				return w.ctx.Err()
			}
			w.denied++
			continue
		}
		err = w.walk(sub, p, depth+1)
		sub.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

var errEnough = errors.New("enough results")

// Match can stop at a mismatched chunk before checking later chunks.
// For syntax checking, replace stars with an ordinary character so the
// entire pattern forms one chunk. Inside a class or escape both are literals.
func validateGlob(pattern string) error {
	_, err := filepath.Match(strings.ReplaceAll(pattern, "*", "x"), "")
	return err
}

func (r *registry) findFiles(ctx context.Context, in findIn) (string, error) {
	root, err := filePathIn(r.dir(ctx), in.Path)
	if err != nil {
		return "", err
	}
	private := r.private()
	if err := private.check(root); err != nil {
		return "", err
	}
	pattern := in.Name
	if in.IgnoreCase {
		pattern = strings.ToLower(pattern)
	}
	if pattern != "" {
		if err := validateGlob(pattern); err != nil {
			return "", fmt.Errorf("bad glob %q: %w", in.Name, err)
		}
	}
	switch in.Type {
	case "", "file", "dir", "symlink":
	case "f", "d", "l":
		in.Type = map[string]string{"f": "file", "d": "dir", "l": "symlink"}[in.Type]
	default:
		return "", fmt.Errorf("type must be file, dir or symlink, not %q", in.Type)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 500
	}
	limit = min(limit, maxSearchResults)
	budget := resultBudget(r.cfg.MaxOutput)

	var b strings.Builder
	found, full := 0, false
	denied, err := walk(ctx, root, in.MaxDepth, private, nil, func(path string, d fs.DirEntry, depth int) error {
		if depth == 0 {
			return nil
		}
		switch in.Type {
		case "file":
			if !d.Type().IsRegular() {
				return nil
			}
		case "dir":
			if !d.IsDir() {
				return nil
			}
		case "symlink":
			if d.Type()&fs.ModeSymlink == 0 {
				return nil
			}
		}
		if pattern != "" {
			name := d.Name()
			if in.IgnoreCase {
				name = strings.ToLower(name)
			}
			if ok, _ := filepath.Match(pattern, name); !ok {
				return nil
			}
		}
		if found == limit {
			return errEnough
		}
		entry := escape(path, false)
		if d.IsDir() {
			entry += string(filepath.Separator)
		}
		entry += "\n"
		if b.Len()+len(entry) > budget && found > 0 {
			full = true
			return errEnough
		}
		found++
		b.WriteString(entry)
		return nil
	})
	if err != nil && !errors.Is(err, errEnough) {
		return "", err
	}
	var notes []string
	switch {
	case full:
		notes = append(notes, fmt.Sprintf("stopped at %d results, when the output was full; narrow the search", found))
	case errors.Is(err, errEnough):
		hint := "narrow the search or raise limit"
		if limit == maxSearchResults {
			hint = "narrow the search" // limit is as high as it goes
		}
		notes = append(notes, fmt.Sprintf("stopped at %d results; %s", limit, hint))
	default:
		notes = append(notes, fmt.Sprintf("%d found", found))
	}
	if denied > 0 {
		notes = append(notes, fmt.Sprintf("%d unreadable entries skipped", denied))
	}
	return b.String() + "[" + strings.Join(notes, "; ") + "]", nil
}

func (r *registry) searchText(ctx context.Context, in searchIn) (string, error) {
	if in.Pattern == "" {
		return "", errors.New("pattern is empty")
	}
	expr := in.expression(in.Pattern, in.Literal)
	if in.Literal {
		expr = regexp.QuoteMeta(expr)
	}
	if in.IgnoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", fmt.Errorf("bad pattern: %w (set literal to search for plain text)", err)
	}
	if in.Glob != "" {
		if err := validateGlob(in.Glob); err != nil {
			return "", fmt.Errorf("bad glob %q: %w", in.Glob, err)
		}
	}
	maxResults := in.MaxResults
	if maxResults <= 0 {
		maxResults = 200
	}
	maxResults = min(maxResults, maxSearchResults)
	root, err := filePathIn(r.dir(ctx), in.Path)
	if err != nil {
		return "", err
	}
	private := r.private()
	if err := private.check(root); err != nil {
		return "", err
	}
	// Results stop when they fill the output: the rest would be clipped
	// away, and keeping them could take more memory than the server has.
	budget := resultBudget(r.cfg.MaxOutput)

	cleared := map[string]bool{} // see checkOpenIn
	var b strings.Builder
	matches, files, searched, skipped, cut := 0, 0, 0, 0, 0
	full := false
	// searchFile searches the file at path, which a walk found as d (or
	// nil: the file searched).
	searchFile := func(path string, d fs.DirEntry) error {
		f, st, err := openEntry(path, d)
		if err != nil {
			if d == nil && errors.Is(err, fs.ErrPermission) {
				return err // the file the caller explicitly asked to search
			}
			skipped++
			return nil
		}
		defer f.Close()
		if err := private.checkOpenIn(f, cleared); err != nil {
			if path == root {
				return err
			}
			skipped++ // gomcp's state under another name
			return nil
		}
		if st.Size() > maxSearchFileSize { // it grew since the walk saw it
			skipped++
			return nil
		}
		// Cancelling the call stops the read, also within one large file,
		// and files that claim a size of 0 (/proc) are read only so far.
		lr := &io.LimitedReader{R: ctxReader{ctx, f}, N: maxSearchFileSize + 1}
		br := bufio.NewReaderSize(lr, 64<<10)
		if head, _ := br.Peek(8000); bytes.IndexByte(head, 0) >= 0 {
			skipped++
			return nil
		}
		searched++
		sc := bufio.NewScanner(br)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
			n, line, err := bufio.ScanLines(data, atEOF)
			if line != nil {
				line = data[:n] // retain the terminator for expressions that consume it
			}
			return n, line, err
		})
		displayPath := escape(path, false)
		hit := false
		for n := 1; sc.Scan(); n++ {
			text := sc.Text()
			if !matchesLine(re, text) {
				continue
			}
			if matches == maxResults {
				return errEnough
			}
			line := strings.ToValidUTF8(strings.TrimRight(text, "\r\n"), "\uFFFD")
			entry := fmt.Sprintf("%s:%d: %s\n", displayPath, n, clipLine(line, 300))
			if b.Len()+len(entry) > budget && matches > 0 {
				full = true
				return errEnough
			}
			if !hit {
				hit = true
				files++
			}
			matches++
			b.WriteString(entry)
		}
		if err := sc.Err(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			skipped++ // a line over 1 MiB: not a text file worth searching
		} else if lr.N == 0 {
			cut++ // it was larger than it said
		}
		return nil
	}

	st, err := os.Stat(root)
	if err != nil {
		return "", pathErr(err)
	}
	var denied int
	switch {
	case !st.IsDir() && !st.Mode().IsRegular():
		// Opening a named pipe would block until a writer comes.
		return "", fmt.Errorf("%s is a %s, not a regular file", root, fileType(st.Mode()))
	case !st.IsDir() && st.Size() > maxSearchFileSize:
		hint := "read it with read_file, a range of lines at a time (offset and limit)"
		if r.enabled("bash", true) {
			hint = "use bash with grep"
		}
		return "", fmt.Errorf("%s is %s; search_text reads files up to %s: %s", root, humanSize(st.Size()), humanSize(maxSearchFileSize), hint)
	case !st.IsDir():
		err = searchFile(root, nil)
	default:
		denied, err = walk(ctx, root, 0, private, cleared, func(path string, d fs.DirEntry, _ int) error {
			if !d.Type().IsRegular() {
				return nil
			}
			if in.Glob != "" {
				if ok, _ := filepath.Match(in.Glob, d.Name()); !ok {
					return nil
				}
			}
			if info, err := d.Info(); err != nil || info.Size() > maxSearchFileSize {
				skipped++
				return nil
			}
			return searchFile(path, d)
		})
	}
	if err != nil && !errors.Is(err, errEnough) {
		return "", err
	}
	summary := fmt.Sprintf("%d matches in %d files (%d files searched", matches, files, searched)
	if skipped > 0 {
		summary += fmt.Sprintf(", %d binary, large or unreadable skipped", skipped)
	}
	if cut > 0 {
		summary += fmt.Sprintf(", %d read only to %s", cut, humanSize(maxSearchFileSize))
	}

	switch {
	case full:
		summary = fmt.Sprintf("stopped at %d matches, when the output was full; narrow path, glob or pattern", matches)
	case errors.Is(err, errEnough):
		hint := "narrow path, glob or pattern, or raise max_results"
		if maxResults == maxSearchResults {
			hint = "narrow path, glob or pattern" // max_results is as high as it goes
		}
		summary = fmt.Sprintf("stopped at %d matches; %s", maxResults, hint)
	}
	if denied > 0 {
		summary += fmt.Sprintf(", %d unreadable directories", denied)
	}
	if !errors.Is(err, errEnough) {
		summary += ")"
	}
	return b.String() + "[" + summary + "]", nil
}
