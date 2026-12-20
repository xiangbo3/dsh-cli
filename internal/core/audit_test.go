// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package core

import (
	"encoding/json"
	"testing"
	"time"

	"dsh-cli/internal/protocol"
)

func msgEv(seq int64) *protocol.SessionEvent {
	return &protocol.SessionEvent{Type: "user/message", Seq: seq,
		Time: time.Now().UnixMilli(),
		Data: json.RawMessage(`{"id":"u` + string(rune('0'+seq%10)) + `","role":"user","content":[{"type":"text","text":"m"}],"source":{"kind":"user"}}`)}
}

// TestMergeTailDedupsOverlap pins the gap-repair dedup: the tail page
// overlaps the live-applied range by construction, and events whose seq
// already backs a published item must not be folded a second time
// (duplicate rows + double-counted totals, audit F/X-d37d8567da).
func TestMergeTailDedupsOverlap(t *testing.T) {
	s := NewStore("http://x")
	for _, seq := range []int64{1, 2, 5} { // 3 and 4 lost (a gap over 2)
		s.Event("s1", msgEv(seq))
	}
	page := &protocol.HistoryResponse{}
	for _, seq := range []int64{1, 2, 3, 4, 5} {
		page.Events = append(page.Events, protocol.HistoryEntry{Event: *msgEv(seq)})
	}
	if fresh := s.MergeTail("s1", page); fresh != 0 {
		t.Fatalf("covering page reported a fresh gap: %d", fresh)
	}
	snap := s.Get("s1")
	seen := map[int64]int{}
	for _, it := range snap.Items {
		seen[it.Seq]++
	}
	for _, seq := range []int64{1, 2, 3, 4, 5} {
		if seen[seq] != 1 {
			t.Fatalf("item seq %d folded %d times, want exactly 1 (items=%d)", seq, seen[seq], len(snap.Items))
		}
	}
}

// TestTrimOlderMovesStreamingIndex pins the cap-trim contract: dropping
// the oldest k items must move (or retire) curItemIdx, or the next
// streaming publish replaces the wrong row or faults (audit F-f2a07a57d3).
func TestTrimOlderMovesStreamingIndex(t *testing.T) {
	tr := NewTranscript()
	for i := 0; i < 6; i++ {
		tr.Items = append(tr.Items, &Item{Kind: KindNote, Seq: int64(i + 1)})
	}
	tr.curItemIdx = 4
	tr.TrimOlder(2)
	if tr.curItemIdx != 2 {
		t.Fatalf("curItemIdx = %d, want 4-2", tr.curItemIdx)
	}
	tr.TrimOlder(3) // the in-flight row itself falls out of the kept window
	if tr.curItemIdx != -1 || tr.curItem != nil {
		t.Fatalf("after dropping the in-flight row: idx=%d cur=%v, want -1/nil", tr.curItemIdx, tr.curItem)
	}
	if len(tr.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(tr.Items))
	}
}

// TestQuestionParkOnePerSession pins the question lifecycle: a re-ask
// (fresh eventId after a reconnect) retires the session's older parked
// batch, and a turn cancel ends the park — the new dialect publishes no
// question/resolved frame, so without these the phantom ask outlives
// the host's interaction forever (audit X-7d33ce7603 / X-617d600824).
func TestQuestionParkOnePerSession(t *testing.T) {
	s := NewStore("http://x")
	qs := func(text string) []protocol.QuestionItem {
		return []protocol.QuestionItem{{Id: "q1", Question: text,
			Intent: &protocol.QuestionIntent{Kind: "plan-review", Approve: "ok\x1b[2Jto"}}}
	}
	s.QuestionRequested("s1", "evt-1", qs("first"))
	s.QuestionRequested("s1", "evt-2", qs("reask"))
	snap := s.Get("s1")
	if len(snap.Questions) != 1 || snap.Questions[0].RpcId != "evt-2" {
		t.Fatalf("parked = %+v, want only the newest batch", snap.Questions)
	}
	if got := snap.Questions[0].Questions[0].Intent.Approve; got != "okto" {
		t.Fatalf("intent.approve = %q, want the escape stripped (G1)", got)
	}
	s.QuestionsCleared("s1")
	if snap = s.Get("s1"); len(snap.Questions) != 0 || len(snap.Approvals) != 0 {
		t.Fatalf("after clear: %d questions, %d approvals, want 0/0", len(snap.Questions), len(snap.Approvals))
	}
}

// TestApprovalStripsTerminals pins the stronger ingress: approval fields
// pass StripTerminal (bare CR/BEL go too), not just the ANSI-sequence
// strip (audit F-d846cb41bc).
func TestApprovalStripsTerminals(t *testing.T) {
	s := NewStore("http://x")
	s.ApprovalRequested("s1", "e1", "a1", "bash\r\nbel:\x07", "c1", "reason\x1b[31m", "")
	snap := s.Get("s1")
	a := snap.Approvals[0]
	for _, v := range []string{a.ToolName, a.Reason} {
		for _, r := range v {
			if r < 0x20 && r != '\n' {
				t.Fatalf("approval field %q still carries control rune %q", v, r)
			}
		}
	}
}
