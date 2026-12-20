// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package ui

import (
	"encoding/json"
	"strings"
	"testing"

	"dsh-cli/internal/app"
	"dsh-cli/internal/protocol"
)

// TestStatusBarKeepsCtxBarOnLongConversation pins the budget drop order:
// a long conversation (big token totals, a running turn's long hint)
// must not drop the context bar — the hint narrows first, the right
// edge (connection + tokens) is never clipped.
func TestStatusBarKeepsCtxBarOnLongConversation(t *testing.T) {
	t.Setenv("DSH_CLI_HOME", t.TempDir())
	a := app.New("http://127.0.0.1:3999")
	m := NewModel(a)
	m.splashOff = true
	m.W, m.H = 80, 24
	m.st.SetActive("s1")
	m.st.MuxProjection("s1", "contextPressure", 1, json.RawMessage(`{"pressureTokens":180000,"projectedTokens":190000,"contextWindow":200000}`))
	// A running turn: the longest hint variant, plus big token totals.
	m.st.Event("s1", &protocol.SessionEvent{Type: "turn/start", Seq: 1, Time: 1000, Data: []byte(`{"turn":1}`)})
	b, _ := json.Marshal(map[string]any{
		"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "hi"}}},
		"usage":   map[string]any{"inputTokens": 1500000, "outputTokens": 90000, "cacheReadTokens": 750000},
	})
	m.st.Event("s1", &protocol.SessionEvent{Type: "assistant/message", Seq: 2, Time: 2000, Data: b})
	got := stripANSI(m.statusBar(80))
	if !strings.Contains(got, "95%") || !strings.Contains(got, "(190.0K/200.0K)") {
		t.Fatalf("ctx bar dropped on a long conversation: %q", got)
	}
	if !strings.Contains(got, "tokens:") {
		t.Fatalf("right edge clipped: %q", got)
	}
	if plainWidth(got) > 80 {
		t.Fatalf("status line overflows the width: %q", got)
	}
}
