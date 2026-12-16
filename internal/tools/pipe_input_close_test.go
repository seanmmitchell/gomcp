package tools

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

type closeProbe struct {
	bytes.Buffer
	closes int
	err    error
}

func (p *closeProbe) Close() error { p.closes++; return p.err }
func TestPendingPipeClose(t *testing.T) {
	sink := &closeProbe{}
	p := pipeJob{stdin: sink}
	p.busy.Store(true)
	if err := p.closeInput(); err == nil || !strings.Contains(err.Error(), "earlier input") || sink.closes != 0 {
		t.Fatalf("busy close %v, closes %d", err, sink.closes)
	}
	p.busy.Store(false)
	if err := p.write(t.Context(), "ready"); err != nil {
		t.Fatal(err)
	}
	if err := p.closeInput(); err != nil {
		t.Fatal(err)
	}
	if err := p.write(t.Context(), "late"); err == nil || sink.String() != "ready" {
		t.Errorf("late input: %q %v", sink.String(), err)
	}
	if err := p.closeInput(); err == nil || sink.closes != 1 {
		t.Errorf("duplicate close %v", err)
	}
	bad := &closeProbe{err: errors.New("close failed")}
	other := pipeJob{stdin: bad}
	if err := other.closeInput(); !errors.Is(err, bad.err) {
		t.Errorf("lost close error: %v", err)
	}
}
