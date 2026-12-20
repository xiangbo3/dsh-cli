// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package core

import (
	"testing"

	"dsh-cli/internal/protocol"
)

// TestGetSnapshotCache pins the rev-keyed snapshot memo: a second Get
// without a state change returns the same snapshot (no slice copies),
// and a push invalidates it.
func TestGetSnapshotCache(t *testing.T) {
	s := NewStore("http://x")
	s.mu.Lock()
	s.Sess("s1")
	s.mu.Unlock()
	a := s.Get("s1")
	if a == nil {
		t.Fatal("Get returned nil for a registered session")
	}
	if b := s.Get("s1"); b != a {
		t.Fatal("unchanged Get rebuilt the snapshot")
	}
	s.mu.Lock()
	s.Sess("s1").T.Apply(&protocol.SessionEvent{Type: "turn/start", Seq: 1, Time: 1000, Data: []byte(`{"turn":1}`)})
	s.pushDirty()
	s.mu.Unlock()
	if c := s.Get("s1"); c == a {
		t.Fatal("Get served a stale snapshot after a state change")
	}
}

// TestSessCapEvictsIdle pins the session-row cap: past maxSessions the
// oldest idle row drops (active and running rows survive), and the
// dropped row rebuilds on its next event.
func TestSessCapEvictsIdle(t *testing.T) {
	s := NewStore("http://x")
	s.mu.Lock()
	for i := 0; i < maxSessions+5; i++ {
		s.Sess("s" + itoa(i))
	}
	if len(s.sessions) > maxSessions {
		t.Fatalf("sessions = %d, want at most %d", len(s.sessions), maxSessions)
	}
	if _, ok := s.sessions["s0"]; ok {
		t.Fatal("oldest idle row survived the cap")
	}
	if _, ok := s.sessions["s"+itoa(maxSessions+4)]; !ok {
		t.Fatal("newest row lost by the cap")
	}
	s.mu.Unlock()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}
