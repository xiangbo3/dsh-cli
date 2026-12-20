// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package ui

import (
	"testing"

	"dsh-cli/internal/app"
)

// TestFence pins S1-3: a panicking body is logged and swallowed (the
// first uiPanicCap carry a stack; the rest only bump the count), and a
// clean body runs through.
func TestFence(t *testing.T) {
	var ran bool
	fence("test", func() {
		ran = true
		panic("boom")
	})
	if !ran {
		t.Fatal("the fenced body must run")
	}
	// A clean body: no recovery, no log, no change.
	fence("test", func() { ran = false })
	if ran {
		t.Fatal("clean body must not be touched")
	}
}

// TestUpdateFence pins the Update wrapper: a panic inside the handler
// drops the message (state unchanged, no command) instead of taking the
// TUI down. The zero model panics on the store access — the fence must
// not let it propagate.
func TestUpdateFence(t *testing.T) {
	var m Model
	out, cmd := m.Update(tickMsg{})
	if out.(*Model) != &m {
		t.Fatal("Update must return the same model")
	}
	if cmd != nil {
		t.Fatalf("dropped frame carries a command: %v", cmd)
	}
}

// TestViewFence pins the View wrapper: a panicking frame renders blank
// for one tick (the fence drops it) and the next message redraws. The
// nil theme dereferences on the first styled row.
func TestViewFence(t *testing.T) {
	t.Setenv("DSH_CLI_HOME", t.TempDir())
	m := NewModel(app.New("http://127.0.0.1:3999"))
	m.splashOff = true
	m.W, m.H = 80, 24 // the full deck derefs the theme (the mini path returns early)
	m.th = nil
	if s := m.View(); s != "" {
		t.Fatalf("panicked frame = %q, want blank (the fence dropped it)", s)
	}
	// A healthy model still renders through the fence.
	if s := scrollModel(t, 2).View(); s == "" {
		t.Fatal("healthy frame rendered blank")
	}
}
