package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestWaitFileLineStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(path, []byte("not "), 0600); err != nil {
		t.Fatal(err)
	}
	check, _, err := waitFile(waitIn{File: path}, regexp.MustCompile("^ready$"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{false, true} {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString("ready\n")
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		if ok, msg, err := check(t.Context()); err != nil || ok != want {
			t.Fatalf("want %v, got %v %q %v", want, ok, msg, err)
		}
	}
}
