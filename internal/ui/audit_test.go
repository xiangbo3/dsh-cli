// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package ui

import (
	"encoding/json"
	"strings"
	"testing"

	"dsh-cli/internal/app"
)

// TestPasteStripsTerminalControl pins the paste ingress (G1): ESC/BEL/CR
// planted in the clipboard must not ride the buffer into every frame;
// newlines (the bar wraps them) and tabs survive.
func TestPasteStripsTerminalControl(t *testing.T) {
	in := &inputLine{}
	in.paste("a\x1b]0;t\x07b\rc\nnext\tkeep")
	got := string(in.val)
	if strings.ContainsAny(got, "\x1b\x07\r") {
		t.Fatalf("pasted buffer %q still carries terminal control bytes", got)
	}
	if !strings.Contains(got, "\n") || !strings.Contains(got, "\t") {
		t.Fatalf("pasted buffer %q must keep newlines and tabs", got)
	}

	e := &lineEdit{}
	e.paste("x\x1b[31my\nz")
	got = string(e.val)
	if strings.ContainsRune(got, 0x1b) {
		t.Fatalf("field buffer %q still carries ESC", got)
	}
	if !strings.Contains(got, " ") || !strings.Contains(got, "z") {
		t.Fatalf("field buffer %q: newlines must fold to spaces, text survive", got)
	}
}

// TestLineEditSeedClampNoPanic pins the host-seeded caret: an editor
// seeded with a byte count over a rune slice (a CJK host title) must not
// fault on the first keystroke — the clamp heals it (audit X-f54c75b60e
// / F-47d0419958 family).
func TestLineEditSeedClampNoPanic(t *testing.T) {
	title := "中文标题" // 12 bytes, 4 runes
	e := lineEdit{val: []rune(title), cur: len(title)}
	e.clampCaret()
	if e.cur != len(e.val) {
		t.Fatalf("caret = %d, want %d after the clamp", e.cur, len(e.val))
	}
	e.insertRunes([]rune{'x'}) // used to panic: slice bounds out of range
	if string(e.val) != "中文标题x" {
		t.Fatalf("value = %q", string(e.val))
	}
	e.delBack()
	if string(e.val) != "中文标题" {
		t.Fatalf("backspace = %q", string(e.val))
	}
}

// TestCtxUsageBoundsHostNumbers pins the bar against host-chosen
// magnitudes: negative tokens floor at zero and absurd values cap, so
// strings.Repeat can never see a negative count (audit F-bec2f8d5d0 —
// one small frame killed the TUI every frame).
func TestCtxUsageBoundsHostNumbers(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := NewModel(app.New("http://127.0.0.1:3999"))
	m.st.SetActive("s1")
	pressure := func(seq int64, v string) {
		m.st.MuxProjection("s1", "contextPressure", seq, json.RawMessage(v))
	}
	pressure(1, `{"pressureTokens":-999999,"contextWindow":10000}`)
	used, _, pct, known := m.ctxUsage()
	if !known || used != 0 || pct != 0 {
		t.Fatalf("negative pressure: used=%d pct=%d, want the 0 floor", used, pct)
	}
	if s, p := m.ctxBar(); s == "" && p == "" {
		// the bar renders (known) — empty styled+plain would mean it vanished
		t.Fatal("ctxBar went empty on floored usage")
	}
	pressure(2, `{"projectedTokens":999999999999999999,"contextWindow":10000}`)
	if used, _, pct, _ := m.ctxUsage(); used < 0 || pct < 0 || pct > 100 {
		t.Fatalf("absurd forecast: used=%d pct=%d, want a capped 0..100 ratio", used, pct)
	}
	m.ctxBar() // strings.Repeat must not fault on a negative filled
}
