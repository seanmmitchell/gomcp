package tools

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTmuxInputChunks(t *testing.T) {
	text := strings.Repeat("a", 4095) + ";" + strings.Repeat("€", 10000) + ";"
	var got strings.Builder
	err := sendTmuxText(text, func(s string) error {
		if len(s) > 4097 || !utf8.ValidString(s) {
			t.Fatalf("invalid chunk of %d bytes", len(s))
		}
		if strings.HasSuffix(s, ";") {
			if !strings.HasSuffix(s, `\;`) {
				t.Fatal("unescaped semicolon")
			}
			s = strings.TrimSuffix(s, `\;`) + ";"
		}
		got.WriteString(s)
		return nil
	})
	if err != nil || got.String() != text {
		t.Fatalf("got %d bytes: %v", got.Len(), err)
	}
	stop := errors.New("stop")
	calls := 0
	if err := sendTmuxText(text, func(string) error { calls++; return stop }); !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("failure: %d %v", calls, err)
	}
}
