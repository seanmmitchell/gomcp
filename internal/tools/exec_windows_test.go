//go:build windows

package tools

import (
	"context"
	"testing"
	"time"
)

// TestQuoteArgs passes arguments that MSYS (Git Bash) would glob,
// brace-expand, unquote or read as @file when left bare, or whose
// backslashes it would take for escapes, and checks that each shell gets
// each one as it is.
func TestQuoteArgs(t *testing.T) {
	dir := t.TempDir()
	for _, sh := range []string{"bash", "sh", "dash"} {
		if !have(sh) {
			continue
		}
		for _, a := range []string{
			`*.go`, `{a,b}`, `'q'`, `@go.mod`, `[a-z]*`, `a"b`, `a\"b`, `C:\Users\o'brien\x\env.sh`, `trailing\`,
			`two\\`, `with space`, "two\nlines", ``, `$HOME`, `%PATH%`, `a\\b`, `\\\\server\\share`,
			`printf '%s' 'a\\b'`, `a\'b`, `\"`, `"`, `\`, `C:/Users/x/a\\b`,
		} {
			res, err := run(context.Background(), runOpts{Dir: dir, Timeout: 30 * time.Second, QuoteArgs: true},
				sh, "-c", `printf '%s' "$1"`, sh, a)
			if err != nil {
				t.Fatal(err)
			}
			if res.Output != a {
				t.Errorf("%s: %q arrived as %q", sh, a, res.Output)
			}
		}
	}
}
