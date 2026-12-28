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

func TestPipeInputKeysAfterEOF(t *testing.T) {
	sink := &closeProbe{}
	p := &pipeJob{stdin: sink}
	signalErr := errors.New("interrupt failed")
	if err := p.sendKeys(t.Context(), []string{"C-c"}, func() error { return signalErr }); !errors.Is(err, signalErr) {
		t.Fatalf("lost interrupt before EOF: %v", err)
	}
	err := p.sendKeys(t.Context(), []string{"C-d", "C-c"}, func() error { t.Fatal("signaled after closing stdin"); return nil })
	if err == nil || !strings.Contains(err.Error(), "closed stdin") || sink.closes != 1 {
		t.Fatalf("after EOF: %v, closes=%d", err, sink.closes)
	}
}

func TestPipeInputCloseDispatch(t *testing.T) {
	m := newJobManager(t.TempDir(), "", "pipe", nil)
	sink := &closeProbe{}
	p := &pipeJob{stdin: sink}
	m.pipes = map[int]*pipeJob{1: p}
	j := jobMeta{ID: 1, Backend: "pipe"}
	input := func(keys ...string) error { return m.input(t.Context(), j, "", false, keys) }
	p.busy.Store(true)
	if err := input("C-d"); err == nil || sink.closes != 0 {
		t.Fatalf("busy close: %v, closes=%d", err, sink.closes)
	}
	p.busy.Store(false)
	// After EOF every key must fail before dispatch, even one that does not write.
	if err := input("C-d", "Tab"); err == nil || !strings.Contains(err.Error(), "closed stdin") || sink.closes != 1 {
		t.Fatalf("after EOF: %v, closes=%d", err, sink.closes)
	}
	if err := input("Enter"); err == nil || sink.Len() != 0 {
		t.Fatalf("later input: %v, wrote=%q", err, sink.String())
	}
	sink.err = errors.New("cannot close")
	m.pipes[j.ID] = &pipeJob{stdin: sink}
	if err := input("C-d"); !errors.Is(err, sink.err) {
		t.Fatalf("close error: %v", err)
	}
}
