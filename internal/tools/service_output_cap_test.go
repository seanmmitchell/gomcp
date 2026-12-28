package tools

import (
	"strings"
	"testing"
)

func TestShowClipped(t *testing.T) {
	props := strings.Repeat("Id=test.service\nDescription=demo\n\n", 500)
	props += "\n" // Exercise an odd exact-fit limit as well as clipped responses.
	for _, limit := range []int{1, 75, 1024, len(props) - 1, len(props)} {
		w := newCapWriter(limit)
		w.Write([]byte(props))
		units, err := checkedShowBlocks(w.String())
		if limit < len(props) {
			if err == nil || len(units) > 0 {
				t.Errorf("limit %d accepted partial result", limit)
			}
		} else if err != nil || len(units) != 500 {
			t.Errorf("complete report: %d %v", len(units), err)
		}
	}
	if showClipped.MatchString("Description=... [7 bytes elided] ...\n") {
		t.Error("property value mistaken for omission")
	}
}
