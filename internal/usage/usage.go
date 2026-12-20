// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

// Package usage is dsh-cli's persistent token-usage statistics. Usage
// folds into a per-session, per-workspace, per-local-day table under
// ~/.dsh-cli (usage.json), and the /status popup's report — all-time
// total, this month, this week, today, per workspace, per session — is
// computed from that table.
//
// The host's cumulative tokenUsage projection is the accounting
// authority: each session's baselines (the live session/projection
// pushes, the tail page's projections block, the roster rows) are
// confirmed in seq order and only their advance over the previous
// baseline is counted — the same numbers the web client shows, the
// in-flight step's sample included. Per-event counting (assistant
// messages) remains the fallback for hosts without the projection,
// idempotent per (session, event seq) so re-loaded history pages never
// double-count. Recording is best-effort throughout — a missing or
// unwritable home directory degrades the statistics, never the app.
package usage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dsh-cli/internal/protocol"
)

const fileVersion = 1

// flushDelay debounces the disk write behind a burst of counted
// messages (a streaming turn emits one assistant message per LLM step).
const flushDelay = time.Second

// maxSeqsPerSession bounds the per-session dedup list: the oldest seqs
// drop once the list grows past it (a re-load of history older than the
// horizon could then double-count; the horizon is far beyond any
// tail/older page a client actually pulls). Var so tests can shrink it.
var maxSeqsPerSession = 20000

// sessionHorizon bounds the per-session tables: a session idle past it
// drops from the document — the file is usage statistics, not the ledger
// of every session ever seen. Var so tests can shrink it.
var sessionHorizon = 90 * 24 * time.Hour

// maxSessions caps the session count in the tables (inside the horizon):
// the oldest by last activity drop past it, so a long-lived install
// stays bounded even for heavy users. Atomic var so tests can shrink it
// while the flush timer reads it.
var maxSessions atomic.Int64

func init() { maxSessions.Store(2000) }

// DayTotals is one local day's token counters (the counts are disjoint,
// mirroring protocol.TokenUsage).
type DayTotals struct {
	In  int `json:"in,omitempty"`
	Out int `json:"out,omitempty"`
	CR  int `json:"cr,omitempty"` // cache-read
	CW  int `json:"cw,omitempty"` // cache-write
	R   int `json:"r,omitempty"`  // reasoning
}

func (d DayTotals) Add(o DayTotals) DayTotals {
	d.In += o.In
	d.Out += o.Out
	d.CR += o.CR
	d.CW += o.CW
	d.R += o.R
	return d
}

// Totals is an aggregated counter set.
type Totals struct {
	In, Out, CR, CW, R int
}

func (t *Totals) addDay(d DayTotals) {
	t.In += d.In
	t.Out += d.Out
	t.CR += d.CR
	t.CW += d.CW
	t.R += d.R
}

// Display is the /status popup's in/out pair: the cache read / write
// volumes ride the input side (the document keeps the counters disjoint).
func (t Totals) Display() (in, out int) { return t.In + t.CR + t.CW, t.Out }

// Count is the in+out token volume with the cache folded in (the same
// sum the popup renders, so the sorts follow the shown figures).
func (t Totals) Count() int {
	in, out := t.Display()
	return in + out
}

// ProjState is one session's last-confirmed host tokenUsage baseline:
// the cumulative total the host reported, at the log seq it covered.
type ProjState struct {
	Seq int64 `json:"seq"`
	In  int   `json:"in"`
	Out int   `json:"out"`
	CR  int   `json:"cr"`
	CW  int   `json:"cw"`
}

// File is the on-disk document (~/.dsh-cli/usage.json).
type File struct {
	V int `json:"v"`
	// Seqs is the counted assistant-message seqs per session (the
	// idempotency set, trimmed to the recent horizon).
	Seqs map[string][]int64 `json:"seqs,omitempty"`
	// Last is the last counted usage's unixmilli per session.
	Last map[string]int64 `json:"last,omitempty"`
	// Proj is the confirmed host tokenUsage baseline per session (the
	// next baseline's counted advance is measured against it).
	Proj map[string]ProjState `json:"proj,omitempty"`
	// Days: session → workspace key → local day → counters.
	Days map[string]map[string]map[string]DayTotals `json:"days,omitempty"`
}

// NamedTotals is one workspace's (or any keyed bucket's) total.
type NamedTotals struct {
	Key string
	T   Totals
}

// SessionTotals is one session's total with its last-activity stamp.
type SessionTotals struct {
	ID     string
	LastTS int64
	T      Totals
}

// Report is the /status popup's data: the fixed calendar windows (local
// time) plus the per-workspace and per-session breakdowns.
type Report struct {
	Total      Totals
	Month      Totals
	Week       Totals
	Day        Totals
	Workspaces []NamedTotals
	Sessions   []SessionTotals
}

// Recorder folds usage into the document. All methods are goroutine-safe
// (the downlink pump records while the UI reads the report).
type Recorder struct {
	path string

	mu    sync.Mutex
	f     File
	seen  map[string]map[int64]bool
	dirty bool

	fmu sync.Mutex
	tm  *time.Timer
}

// DefaultPath is the document's location: ~/.dsh-cli/usage.json ("" and
// false when the home directory is unresolvable).
func DefaultPath() (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	return filepath.Join(home, ".dsh-cli", "usage.json"), true
}

// New opens the document at path (missing: start empty; corrupt: quarantine
// as <path>.bad-<unix> and start empty) so one bad write never hides the
// whole history again.
func New(path string) *Recorder {
	r := &Recorder{
		path: path,
		f: File{
			V:    fileVersion,
			Seqs: map[string][]int64{},
			Last: map[string]int64{},
			Proj: map[string]ProjState{},
			Days: map[string]map[string]map[string]DayTotals{},
		},
		seen: map[string]map[int64]bool{},
	}
	if b, err := os.ReadFile(path); err == nil {
		var f File
		if json.Unmarshal(b, &f) == nil && f.V == fileVersion {
			if f.Seqs == nil {
				f.Seqs = map[string][]int64{}
			}
			if f.Last == nil {
				f.Last = map[string]int64{}
			}
			if f.Proj == nil {
				f.Proj = map[string]ProjState{}
			}
			if f.Days == nil {
				f.Days = map[string]map[string]map[string]DayTotals{}
			}
			r.f = f
			for sid, seqs := range f.Seqs {
				set := make(map[int64]bool, len(seqs))
				for _, s := range seqs {
					set[s] = true
				}
				r.seen[sid] = set
			}
			r.mu.Lock()
			r.pruneLocked(time.Now()) // a long-idle install starts bounded
			r.mu.Unlock()
			return r
		}
		_ = os.Rename(path, fmt.Sprintf("%s.bad-%d", path, time.Now().Unix()))
	}
	return r
}

// Record folds one assistant message's usage into the document and
// reports whether it was new (false: an already-counted seq, or zero
// counters). ts is the event's unixmilli (0: now), seq the per-session
// event seq (0: no idempotency), ws the workspace key (a workspace id,
// a cwd path, or "" filed under "unknown").
func (r *Recorder) Record(sid, ws string, ts, seq int64, u *protocol.TokenUsage) bool {
	if sid == "" || u == nil {
		return false
	}
	if u.InputTokens == 0 && u.OutputTokens == 0 && u.CacheReadTokens == 0 &&
		u.CacheWriteTokens == 0 && u.ReasoningTokens == 0 {
		return false
	}
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	key := ws
	if key == "" {
		key = "unknown"
	}
	day := time.UnixMilli(ts).Format("2006-01-02")

	r.mu.Lock()
	defer r.mu.Unlock()

	if seq > 0 {
		set := r.seen[sid]
		if set == nil {
			set = map[int64]bool{}
			r.seen[sid] = set
		}
		if set[seq] {
			return false
		}
		set[seq] = true
		r.f.Seqs[sid] = append(r.f.Seqs[sid], seq)
		if n := len(r.f.Seqs[sid]) - maxSeqsPerSession; n > 0 {
			// Trim the horizon and rebuild that session's set.
			kept := r.f.Seqs[sid][n:]
			set = make(map[int64]bool, len(kept))
			for _, s := range kept {
				set[s] = true
			}
			r.f.Seqs[sid] = kept
			r.seen[sid] = set
		}
	}

	r.addDayLocked(sid, key, ts, day, DayTotals{
		In: u.InputTokens, Out: u.OutputTokens,
		CR: u.CacheReadTokens, CW: u.CacheWriteTokens, R: u.ReasoningTokens,
	})
	if ts > r.f.Last[sid] {
		r.f.Last[sid] = ts
	}
	r.dirty = true
	r.scheduleFlush()
	return true
}

// addDayLocked folds one counter set into the day table (callers hold
// r.mu).
func (r *Recorder) addDayLocked(sid, key string, ts int64, day string, d DayTotals) {
	sdays := r.f.Days[sid]
	if sdays == nil {
		sdays = map[string]map[string]DayTotals{}
		r.f.Days[sid] = sdays
	}
	wsdays := sdays[key]
	if wsdays == nil {
		wsdays = map[string]DayTotals{}
		sdays[key] = wsdays
	}
	wsdays[day] = wsdays[day].Add(d)
}

// advance clamps a baseline delta component at zero: the cumulative
// host total moves only forward, so a step down is out-of-order noise,
// not a correction.
func advance(now, prev int) int {
	if now > prev {
		return now - prev
	}
	return 0
}

// RecordProjection confirms one host tokenUsage baseline (the session's
// cumulative total as of seq) and counts its advance over the session's
// previous baseline — the live pushes, tail pages and roster rows all
// confirm through here, in seq order, so none double-counts. The first
// baseline counts the cumulative minus the session's already-recorded
// total (the per-event fallback's work): that repairs what per-event
// counting missed — pruned history, web-only steps — without
// re-counting what it already had. ts is the confirmation instant (0:
// now); the counted advance is filed on that day.
//
// Returns whether a positive advance was counted.
func (r *Recorder) RecordProjection(sid, ws string, ts, seq int64, u *protocol.TokenUsageHost) bool {
	if sid == "" || u == nil || seq <= 0 {
		return false
	}
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	key := ws
	if key == "" {
		key = "unknown"
	}
	day := time.UnixMilli(ts).Format("2006-01-02")

	r.mu.Lock()
	defer r.mu.Unlock()

	prev := r.f.Proj[sid]
	if prev.Seq >= seq {
		// A re-delivered or stale baseline (lower seqs carry lower
		// cumulative values by the host's accounting).
		return false
	}
	d := DayTotals{
		In:  advance(u.In, prev.In),
		Out: advance(u.Out, prev.Out),
		CR:  advance(u.CR, prev.CR),
		CW:  advance(u.CW, prev.CW),
	}
	if prev.Seq == 0 {
		// First baseline: subtract what per-event counting already has.
		rec := r.recordedTotalLocked(sid)
		d.In = advance(d.In, rec.In)
		d.Out = advance(d.Out, rec.Out)
		d.CR = advance(d.CR, rec.CR)
		d.CW = advance(d.CW, rec.CW)
	}
	r.f.Proj[sid] = ProjState{Seq: seq, In: u.In, Out: u.Out, CR: u.CR, CW: u.CW}
	// Stamp the activity even when the advance is zero: a baseline
	// confirms the session was live at ts, and the prune ages by Last.
	if ts > r.f.Last[sid] {
		r.f.Last[sid] = ts
	}
	if d.In == 0 && d.Out == 0 && d.CR == 0 && d.CW == 0 {
		// The baseline and stamp still moved: persist them, or a
		// process exit before the next counting flush re-derives
		// this confirmation from scratch.
		r.dirty = true
		r.scheduleFlush()
		return false
	}
	r.addDayLocked(sid, key, ts, day, d)
	r.dirty = true
	r.scheduleFlush()
	return true
}

// recordedTotalLocked is the session's counted total so far (all
// workspaces, all days; callers hold r.mu).
func (r *Recorder) recordedTotalLocked(sid string) DayTotals {
	var t DayTotals
	for _, wsdays := range r.f.Days[sid] {
		for _, d := range wsdays {
			t = t.Add(d)
		}
	}
	return t
}

// pruneLocked bounds the per-session tables (callers hold r.mu): a
// session idle past sessionHorizon drops from them (Last stamp older
// than the cutoff), and past maxSessions the oldest by last activity
// drop. The confirmed baseline (Proj) survives the prune — dropping it
// would make the session's next baseline recount its whole cumulative
// total, not its advance since the last confirmation.
func (r *Recorder) pruneLocked(now time.Time) {
	cutoff := now.Add(-sessionHorizon).UnixMilli()
	// The union of sessions present in any per-session table, baselines
	// included: a session with only a confirmed baseline (no dedup seqs,
	// day tables or stamp) still grows memory, and the cap pass must
	// reach it.
	ids := map[string]bool{}
	for sid := range r.f.Seqs {
		ids[sid] = true
	}
	for sid := range r.f.Last {
		ids[sid] = true
	}
	for sid := range r.f.Days {
		ids[sid] = true
	}
	for sid := range r.f.Proj {
		ids[sid] = true
	}
	aged := map[string]bool{}
	for sid := range ids {
		// No Last stamp: the activity time is unknown, so the session is
		// kept (the cap pass still reaches it).
		if ts, ok := r.f.Last[sid]; ok && ts < cutoff {
			r.dropSessionLocked(sid)
			aged[sid] = true
		}
	}
	limit := int(maxSessions.Load())
	if len(ids)-len(aged) > limit {
		type entry struct {
			sid string
			ts  int64
		}
		list := make([]entry, 0, len(ids))
		for sid := range ids {
			if aged[sid] {
				continue
			}
			list = append(list, entry{sid, r.f.Last[sid]})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].ts != list[j].ts {
				return list[i].ts < list[j].ts
			}
			return list[i].sid < list[j].sid
		})
		for _, e := range list[:len(list)-limit] {
			r.dropSessionLocked(e.sid)
			// A cap eviction forgets the baseline too: the session is
			// gone entirely, so its next baseline counts from zero
			// (like a first baseline) instead of advancing over a
			// stamp no other table remembers.
			delete(r.f.Proj, e.sid)
		}
	}
}

// dropSessionLocked removes one session's per-session state (dedup seqs,
// the in-memory set, the last-activity stamp, the day tables) — callers
// hold r.mu.
func (r *Recorder) dropSessionLocked(sid string) {
	delete(r.f.Seqs, sid)
	delete(r.seen, sid)
	delete(r.f.Last, sid)
	delete(r.f.Days, sid)
}

// SessionTotal is one session's counted total (all workspaces, all days).
func (r *Recorder) SessionTotal(sid string) DayTotals {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recordedTotalLocked(sid)
}

// ProjectionManaged reports whether the session's totals are owned by
// the host's tokenUsage baselines: per-event counting must then skip
// the session (the baselines already include its assistant messages).
func (r *Recorder) ProjectionManaged(sid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Proj[sid].Seq > 0
}

// scheduleFlush arms the debounced write (callers hold r.mu; the timer
// callback takes the locks in the same order — mu then fmu).
func (r *Recorder) scheduleFlush() {
	r.fmu.Lock()
	defer r.fmu.Unlock()
	if r.tm != nil {
		r.tm.Stop()
	}
	r.tm = time.AfterFunc(flushDelay, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.flushLocked()
	})
}

// flushLocked writes the document (temp file + rename) when dirty.
// Callers hold r.mu; disk problems are swallowed (best-effort).
func (r *Recorder) flushLocked() {
	if !r.dirty {
		return
	}
	r.pruneLocked(time.Now()) // a long session's idle ones age out before the write
	b, err := json.MarshalIndent(&r.f, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o755); err != nil {
		return
	}
	tmp := r.path + ".tmp"
	// 0600: per-session token totals — private stat, not world data
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return
	}
	if err := os.Rename(tmp, r.path); err != nil {
		_ = os.Remove(tmp)
		return
	}
	r.dirty = false
}

// Close flushes any pending totals to disk.
func (r *Recorder) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushLocked()
}

// Report computes the popup's data. now pins the calendar (tests pass a
// fixed instant); the windows follow the local calendar: today = the
// current local day, week = the current Monday-based week, month = the
// current local month. A day that falls in several windows counts in
// each of them (today is in this week and this month).
func (r *Recorder) Report(now time.Time) *Report {
	r.mu.Lock()
	defer r.mu.Unlock()

	d := now.In(time.Local)
	today := d.Format("2006-01-02")
	month := d.Format("2006-01") + "-"
	// Monday-based ISO week: the seven day keys of the current week.
	monday := d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
	week := make(map[string]bool, 7)
	for i := 0; i < 7; i++ {
		week[monday.AddDate(0, 0, i).Format("2006-01-02")] = true
	}

	rep := &Report{}
	ws := map[string]*Totals{}
	sess := map[string]*SessionTotals{}
	for sid, wss := range r.f.Days {
		st := &SessionTotals{ID: sid, LastTS: r.f.Last[sid]}
		for wsKey, days := range wss {
			t := ws[wsKey]
			if t == nil {
				t = &Totals{}
				ws[wsKey] = t
			}
			for k, v := range days {
				st.T.addDay(v)
				t.addDay(v)
				rep.Total.addDay(v)
				if k == today {
					rep.Day.addDay(v)
				}
				if week[k] {
					rep.Week.addDay(v)
				}
				if strings.HasPrefix(k, month) {
					rep.Month.addDay(v)
				}
			}
		}
		sess[sid] = st
	}
	for k, t := range ws {
		rep.Workspaces = append(rep.Workspaces, NamedTotals{Key: k, T: *t})
	}
	sort.Slice(rep.Workspaces, func(i, j int) bool {
		a, b := rep.Workspaces[i], rep.Workspaces[j]
		if a.T.Count() != b.T.Count() {
			return a.T.Count() > b.T.Count()
		}
		return a.Key < b.Key
	})
	for _, st := range sess {
		rep.Sessions = append(rep.Sessions, *st)
	}
	sort.Slice(rep.Sessions, func(i, j int) bool {
		a, b := rep.Sessions[i], rep.Sessions[j]
		if a.LastTS != b.LastTS {
			return a.LastTS > b.LastTS
		}
		return a.ID < b.ID
	})
	return rep
}
