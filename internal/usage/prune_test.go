// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package usage

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"dsh-cli/internal/protocol"
)

// TestPruneIdleSessions pins R1-2: a session idle past sessionHorizon
// ages out of every per-session table; a fresh one stays.
func TestPruneIdleSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	u := &protocol.TokenUsage{InputTokens: 10, OutputTokens: 5}
	r.Record("stale", "ws", time.Now().Add(-100*24*time.Hour).UnixMilli(), 1, u)
	r.Record("fresh", "ws", time.Now().UnixMilli(), 1, u)
	r.mu.Lock()
	r.pruneLocked(time.Now())
	r.mu.Unlock()
	r.Close() // settles the flush timer: it must not race the test's reads
	for _, sid := range []string{"stale"} {
		if _, ok := r.f.Seqs[sid]; ok {
			t.Fatalf("idle %s: dedup seqs survived", sid)
		}
		if _, ok := r.f.Last[sid]; ok {
			t.Fatalf("idle %s: last-activity stamp survived", sid)
		}
		if _, ok := r.f.Days[sid]; ok {
			t.Fatalf("idle %s: day tables survived", sid)
		}
	}
	if _, ok := r.f.Days["fresh"]; !ok {
		t.Fatal("fresh session pruned")
	}
}

// TestPruneSessionCap pins the session-count cap: inside the horizon the
// oldest by last activity drop past maxSessions.
func TestPruneSessionCap(t *testing.T) {
	oldCap := maxSessions.Load()
	maxSessions.Store(2)
	defer func() { maxSessions.Store(oldCap) }()

	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	u := &protocol.TokenUsage{InputTokens: 1, OutputTokens: 1}
	now := time.Now()
	for i := 0; i < 5; i++ {
		// s0 is newest (ts highest), s4 oldest.
		r.Record(fmt.Sprintf("s%d", i), "ws", now.Add(-time.Duration(i)*time.Second).UnixMilli(), int64(i+1), u)
	}
	r.mu.Lock()
	r.pruneLocked(now.Add(time.Hour))
	r.mu.Unlock()
	if len(r.f.Days) != 2 {
		t.Fatalf("sessions = %d, want the cap %d", len(r.f.Days), maxSessions.Load())
	}
	for _, sid := range []string{"s0", "s1"} {
		if _, ok := r.f.Days[sid]; !ok {
			t.Fatalf("newest %s pruned", sid)
		}
	}
	r.Close() // before the deferred restore: the timer must not read maxSessions
}

// TestPruneKeepsBaseline pins the Proj exception: a pruned session's
// confirmed baseline survives (dropping it would make the next baseline
// recount the session's whole cumulative total), and a resumed session
// then counts only its advance over it.
func TestPruneKeepsBaseline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	old := time.Now().Add(-100 * 24 * time.Hour)
	r.RecordProjection("old", "ws", old.UnixMilli(), 5, &protocol.TokenUsageHost{In: 100, Out: 50, CR: 10, CW: 2})
	r.mu.Lock()
	r.pruneLocked(time.Now())
	r.mu.Unlock()
	if _, ok := r.f.Days["old"]; ok {
		t.Fatal("pruned session's day tables survived")
	}
	if _, ok := r.f.Last["old"]; ok {
		t.Fatal("pruned session's stamp survived")
	}
	if r.f.Proj["old"].Seq != 5 {
		t.Fatalf("confirmed baseline lost by the prune: %+v", r.f.Proj["old"])
	}
	// The resumed baseline counts the advance over the kept one.
	if !r.RecordProjection("old", "ws", time.Now().UnixMilli(), 6, &protocol.TokenUsageHost{In: 150, Out: 60, CR: 10, CW: 2}) {
		t.Fatal("resumed baseline advance not counted")
	}
	if got := r.SessionTotal("old"); got.In != 50 || got.Out != 10 || got.CR != 0 || got.CW != 0 {
		t.Fatalf("resumed total = %+v, want the advance only (50/10/0/0)", got)
	}
	r.Close() // settle the flush timer against the other tests' var restore
}

// TestPruneCapReachesBaselines pins that baseline-only sessions count
// toward the cap: a session known only through its confirmed Proj
// (no dedup seqs or day tables) is evicted past maxSessions, baseline
// included — the union must reach Proj, not just the other tables.
func TestPruneCapReachesBaselines(t *testing.T) {
	oldCap := maxSessions.Load()
	maxSessions.Store(1)
	defer func() { maxSessions.Store(oldCap) }()

	path := filepath.Join(t.TempDir(), "usage.json")
	r := New(path)
	now := time.Now()
	r.RecordProjection("old", "ws", now.Add(-time.Hour).UnixMilli(), 1, &protocol.TokenUsageHost{In: 10, Out: 5, CR: 1, CW: 1})
	r.RecordProjection("new", "ws", now.UnixMilli(), 1, &protocol.TokenUsageHost{In: 20, Out: 5, CR: 1, CW: 1})
	r.mu.Lock()
	r.pruneLocked(now)
	r.mu.Unlock()
	if _, ok := r.f.Proj["old"]; ok {
		t.Fatal("baseline-only oldest session survived the cap")
	}
	if _, ok := r.f.Proj["new"]; !ok {
		t.Fatal("newest baseline lost by the cap")
	}
	r.Close()
}
