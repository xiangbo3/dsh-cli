// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package core

import (
	"testing"
	"fmt"

	"dsh-cli/internal/protocol"
)

func TestSetActiveEvictsDepartedFold(t *testing.T) {
	s := NewStore("http://x")
	s.Event("s1", &protocol.SessionEvent{Type: "user/message", Seq: 1, Time: 1000,
		Data: []byte(`{"id":"m1","role":"user","content":[{"type":"text","text":"hi"}],"source":{"kind":"user"}}`)})
	if n := len(s.sessions["s1"].T.Items); n == 0 {
		t.Fatal("fold empty before switch")
	}
	s.SetActive("s1")
	s.SetActive("s2")
	if n := len(s.sessions["s1"].T.Items); n != 0 {
		t.Fatalf("departed fold not evicted: %d items", n)
	}
	if !s.sessions["s1"].HasMore {
		t.Fatal("evicted fold should mark HasMore for reload")
	}
	if s.sessions["s1"].T.MaxSeq() != 1 {
		t.Fatal("eviction must keep the seq watermark")
	}
}

// TestRosterRebaselineKeepsOrderConsistent guards the dangling-order
// panic: a roster rebuild of cap-crossing size used to let the Sess()
// eviction drop rows the rebuild had already placed in the fresh order,
// and the next resortOrder (any activity frame) dereferenced the nil
// row. Every order id must resolve to a live row, and re-sorting must
// not fault.
func TestRosterRebaselineKeepsOrderConsistent(t *testing.T) {
	s := NewStore("http://x")
	// One live-event row outside the roster (unlisted, evictable).
	s.Event("ghost", &protocol.SessionEvent{Type: "user/message", Seq: 1, Time: 1000,
		Data: []byte(`{"id":"m1","role":"user","content":[{"type":"text","text":"hi"}],"source":{"kind":"user"}}`)})
	items := make([]protocol.SessionSummary, 0, maxSessions+1)
	for i := 0; i <= maxSessions; i++ { // one row past the cap
		items = append(items, protocol.SessionSummary{
			SessionId: fmt.Sprintf("s%02d", i),
			UpdatedAt: int64(1000 + i),
		})
	}
	s.SetSessions(items)
	order := s.Order()
	if len(order) != len(items) {
		t.Fatalf("roster order lost rows: %d ids for %d summaries", len(order), len(items))
	}
	for _, id := range order {
		if s.SummaryFor(id) == nil {
			t.Fatalf("dangling order entry %q (row evicted by the cap)", id)
		}
	}
	s.TouchActivity("s01", 9_999_999) // the frames-pump panic site
	if sum := s.SummaryFor("s01"); sum == nil || sum.UpdatedAt != 9_999_999 {
		t.Fatal("touch lost")
	}
	if got := s.Order(); got[0] != "s01" {
		t.Fatalf("resortOrder did not move the touched row to the head: %v", got[:2])
	}
}

// TestEventSideStateInvalidatesSnapshotCache guards the memoized Get:
// a session/title event folds no transcript row (changed=false) but
// writes session state; without the rev bump the cache serves the
// pre-event snapshot forever (renames never land in the UI).
func TestEventSideStateInvalidatesSnapshotCache(t *testing.T) {
	s := NewStore("http://x")
	s.EnsureRow("s1")
	s.SetActive("s1")
	if snap := s.Get("s1"); snap == nil || snap.Title != "" {
		t.Fatal("cold snapshot wrong")
	}
	s.Event("s1", &protocol.SessionEvent{Type: "session/title", Seq: 2, Time: 1000,
		Data: []byte(`{"title":"Renamed"}`)})
	snap := s.Get("s1")
	if snap == nil {
		t.Fatal("no snapshot")
	}
	if snap.Title != "Renamed" {
		t.Fatalf("stale cached snapshot: title %q", snap.Title)
	}
}
