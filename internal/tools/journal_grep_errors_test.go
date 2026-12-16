package tools

import (
	"strings"
	"testing"
)

func TestJournalGrepErrors(t *testing.T) {
	for _, msg := range []string{"", "-- No entries --\n", " \n"} {
		out, err := journalEntries(result{Output: msg, ExitCode: 1}, "test")
		if out != "-- No entries --" || err != nil {
			t.Errorf("%q: %q %v", msg, out, err)
		}
	}
	for _, msg := range []string{"Failed to parse timestamp", "sudo: permission denied", "-- No entries --\nfailed"} {
		out, err := journalEntries(result{Output: msg, ExitCode: 1}, "test")
		if err == nil || !strings.Contains(err.Error(), msg) || out != "" {
			t.Errorf("%q: %q %v", msg, out, err)
		}
	}
	if _, err := journalEntries(result{ExitCode: 1}, ""); err == nil {
		t.Error("exit 1 without grep succeeded")
	}
	if _, err := journalEntries(result{ExitCode: 2}, "test"); err == nil {
		t.Error("exit 2 succeeded")
	}
}
