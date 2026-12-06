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
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxSearchFileSize: search_text skips larger files.
const maxSearchFileSize = 32 << 20

// pseudoFS are skipped when a walk passes through them: they are huge,
// synthetic or block on read.
var pseudoFS = map[string]bool{"/proc": true, "/sys": true, "/dev": true}

type findIn struct {
	Path       string `json:"path,omitempty" jsonschema:"directory to search (default: the home directory)"`
	Name       string `json:"name,omitempty" jsonschema:"glob matched against each entry's base name, e.g. *.conf or id_*"`
	Type       string `json:"type,omitempty" jsonschema:"only entries of this type: file, dir or symlink"`
	MaxDepth   int    `json:"max_depth,omitempty" jsonschema:"how many directory levels below path to descend (default: unlimited)"`
	IgnoreCase bool   `json:"ignore_case,omitempty" jsonschema:"match name case-insensitively"`
	Limit      int    `json:"limit,omitempty" jsonschema:"most results to return (default 500)"`
}

type searchIn struct {
	Pattern    string `json:"pattern" jsonschema:"RE2 regular expression (or plain text with literal) to look for in each line"`
	Path       string `json:"path,omitempty" jsonschema:"file or directory to search (default: the home directory)"`
	Glob       string `json:"glob,omitempty" jsonschema:"only search files whose base name matches this glob, e.g. *.py"`
	IgnoreCase bool   `json:"ignore_case,omitempty" jsonschema:"case-insensitive match"`
	Literal    bool   `json:"literal,omitempty" jsonschema:"treat pattern as plain text, not a regular expression"`
	MaxResults int    `json:"max_results,omitempty" jsonschema:"most matching lines to return (default 200)"`
}

func (r *registry) addSearch() {
	add(r, &mcp.Tool{
		Name:  "find_files",
		Title: "Find files",
		Description: "Find files and directories under a path by name glob, type and depth, like find(1). " +
			"/proc, /sys and /dev are skipped. Unreadable directories are counted, not fatal.",
	}, false, r.findFiles)

	add(r, &mcp.Tool{
		Name:  "search_text",
		Title: "Search file contents",
		Description: "Search the lines of a file, or of every text file under a directory, for a regular " +
			"expression, like grep -rn. Returns path:line: text. Binary files, files over 32 MiB and " +
			"/proc, /sys and /dev are skipped.",
	}, false, r.searchText)
}

// walk calls fn for every entry under root, depth 0 being root itself. It
// skips the pseudo file systems and counts unreadable directories.
func walk(ctx context.Context, root string, maxDepth int, fn func(path string, d fs.DirEntry, depth int) error) (denied int, err error) {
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

var errEnough = errors.New("enough results")

func (r *registry) findFiles(ctx context.Context, in findIn) (string, error) {
	root := expandPath(in.Path)
	pattern := in.Name
	if in.IgnoreCase {
		pattern = strings.ToLower(pattern)
	}
	if pattern != "" {
		if _, err := filepath.Match(pattern, ""); err != nil {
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

	var b strings.Builder
	found := 0
	denied, err := walk(ctx, root, in.MaxDepth, func(path string, d fs.DirEntry, depth int) error {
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
		found++
		if found > limit {
			return errEnough
		}
		b.WriteString(path)
		if d.IsDir() {
			b.WriteString(string(filepath.Separator))
		}
		b.WriteByte('\n')
		return nil
	})
	if err != nil && !errors.Is(err, errEnough) {
		return "", err
	}
	var notes []string
	if errors.Is(err, errEnough) {
		notes = append(notes, fmt.Sprintf("stopped at %d results; narrow the search or raise limit", limit))
	} else {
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
	expr := in.Pattern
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
		if _, err := filepath.Match(in.Glob, ""); err != nil {
			return "", fmt.Errorf("bad glob %q: %w", in.Glob, err)
		}
	}
	maxResults := in.MaxResults
	if maxResults <= 0 {
		maxResults = 200
	}
	root := expandPath(in.Path)

	var b strings.Builder
	matches, files, searched, skipped := 0, 0, 0, 0
	searchFile := func(path string) error {
		f, err := os.Open(path)
		if err != nil {
			skipped++
			return nil
		}
		defer f.Close()
		br := bufio.NewReaderSize(f, 64<<10)
		if head, _ := br.Peek(8000); bytes.IndexByte(head, 0) >= 0 {
			skipped++
			return nil
		}
		searched++
		sc := bufio.NewScanner(br)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		hit := false
		for n := 1; sc.Scan(); n++ {
			if !re.Match(sc.Bytes()) {
				continue
			}
			if !hit {
				hit = true
				files++
			}
			matches++
			if matches > maxResults {
				return errEnough
			}
			line := strings.ToValidUTF8(strings.TrimRight(sc.Text(), "\r"), "�")
			fmt.Fprintf(&b, "%s:%d: %s\n", path, n, clipLine(line, 300))
		}
		if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
			skipped++ // a line over 1 MiB: not a text file worth searching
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
	case !st.IsDir():
		err = searchFile(root)
	default:
		denied, err = walk(ctx, root, 0, func(path string, d fs.DirEntry, _ int) error {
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
			return searchFile(path)
		})
	}
	if err != nil && !errors.Is(err, errEnough) {
		return "", err
	}
	summary := fmt.Sprintf("%d matches in %d files (%d files searched", min(matches, maxResults), files, searched)
	if skipped > 0 {
		summary += fmt.Sprintf(", %d binary, large or unreadable skipped", skipped)
	}
	if denied > 0 {
		summary += fmt.Sprintf(", %d unreadable directories", denied)
	}
	summary += ")"
	if errors.Is(err, errEnough) {
		summary = fmt.Sprintf("stopped at %d matches; narrow path, glob or pattern, or raise max_results", maxResults)
	}
	return b.String() + "[" + summary + "]", nil
}
