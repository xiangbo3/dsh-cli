// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package core

import (
	"encoding/json"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dsh-cli/internal/protocol"
	"dsh-cli/internal/textutil"
)

// Notice is a user-facing toast/bell event.
type Notice struct {
	Level string // "info" | "ok" | "warn" | "err"
	Text  string
	Sess  string
	Bell  bool
	Life  time.Duration // toast lifetime (0 = UI default; longer for boot-grade hints)
}

// TurnEndInfo is the flash payload shown when a turn finishes.
type TurnEndInfo struct {
	Kind   string // protocol TurnEndReason.Kind
	Reason string
	Sess   string
	Ms     int64
	In     int // input plus cache reads (this turn)
	Out    int
	Cache  int // the re-read cache share of In
	At     time.Time
	Error  string
}

// ApprovalPend is one pending approval frame awaiting a client response.
type ApprovalPend struct {
	RpcId      string
	SessionId  string
	ApprovalId string
	ToolName   string
	CallId     string
	Reason     string
	Args       string
}

// QuestionPend is one pending ask-user batch.
type QuestionPend struct {
	RpcId     string
	SessionId string
	Questions []protocol.QuestionItem
}

// Sess is the per-session live state.
type Sess struct {
	S *protocol.SessionSummary
	T *Transcript

	Running     bool
	Todos       []protocol.TodoItem
	Goal        *protocol.GoalProjected
	Permission  *protocol.PermissionProjection // "permissions" projection (current preset + table)
	PlanMode    bool
	Ctx         *protocol.RequestContextData
	CtxPressure *ContextPressure         // "contextPressure" projection (live footprint)
	ModelSel    *protocol.ModelSelection // last applied model selection (name + effort)
	Models      *protocol.SessionModels  // advertised model catalog (id -> display name for the top bar)
	Queue       []protocol.QueuedInboxItem
	Jobs        []protocol.JobView
	HasMore     bool
	MaxMsgsOld  int64 // seq passed to the last LoadOlder (pagination cursor)

	proj      map[string]projVal
	title     string // last session/title event (projection fallback)
	titleProj string // cached decode of the "title" projection (write-through, avoids a json.Unmarshal per titleLocked call)
	approvals map[string]*ApprovalPend
	questions map[string]*QuestionPend
	flash     *TurnEndInfo
	fresh     bool // activity while inactive (list dot)
}

type projVal struct {
	Seq int64
	V   json.RawMessage
}

// Store is the shared state engine. The UI reads through RLock; writers are
// the RPC facade and the downlink pump.
type Store struct {
	mu sync.RWMutex

	base         string
	host         *protocol.HostDescription
	sessions     map[string]*Sess
	order        []string
	active       string
	connected    bool
	rosterListed bool // session.list has answered once (baseline landed)
	rosterCashed bool // boot: the previously persisted roster is installed (stale-while-revalidate; the live baseline overwrites it)

	// Workspace registry (workspace.list baseline + host-stream frames).
	workspaces map[string]*protocol.WorkspaceView
	wsOrder    []string
	archived   map[string]bool
	wsListed   bool
	wsCashed   bool              // boot: the previously persisted registry is installed
	wsBind     map[string]string // session → workspace seeded at creation (authoritative membership before the registry row lists it)

	// modelWin caches each model's advertised context window
	// (ModelKey → tokens), fed by the settings catalog and request/context
	// events: after a model switch the pressure projection keeps naming
	// the previous model's window until the new model's first request.
	modelWin map[string]int

	// permCatalog is the cached process-level permission preset table
	// (permissionPresets/catalog): the session projection publishes only
	// the current preset, so the cycle order has no other source.
	// permTried records that a read was attempted; an empty table with
	// tried set is a deployment without the preset plugin, and the cycle
	// falls back to the standard table without re-dialing per keypress.
	permCatalog []protocol.PermissionOption
	permTried   bool

	dirty   chan struct{}
	notices chan Notice
	turnEnd chan *TurnEndInfo

	// turnEndTexter, when set, renders the turn-end toast copy on the
	// store's own goroutine (the UI installs a locale-aware one; it is
	// read through an atomic pointer because the downlink may run while
	// the UI swaps languages).
	turnEndTexter atomic.Pointer[TurnEndTexter]

	// activeChanged, when set, points the transcript follow stream at
	// the focused session (the app installs it; the downlink may run
	// while the UI swaps focus, so it is read atomically).
	activeChanged atomic.Pointer[ActiveChangedFn]

	// hostSkewMs estimates host epoch − local epoch (ms): event times are
	// host-native while the UI's render clock is local, so every readout
	// that compares a host timestamp against local now shifts it by this
	// first. Estimated as the minimum recent (localReceive − ev.Time):
	// an event can never arrive before it was made, so the smallest
	// observed gap is the best skew estimate and stale replay pages only
	// add large values the minimum ignores.
	hostSkewMs  int64
	skewSamples []int64
	// lastSkewHost paces the samples: one per second of host time (the
	// window then spans real seconds instead of a first-frame burst).
	lastSkewHost int64

	// listed marks the ids the current roster baseline (SetSessions)
	// carries: host-listed rows are the roster itself, bounded by the
	// host's own list — the Sess() eviction must not drop one mid-
	// rebuild (a dropped id still sitting in the fresh order dangles:
	// every order-consumer looks its row up in sessions).
	listed map[string]bool

	// approvalIdx maps a pending approval's stable id to its session, so
	// ApprovalResolved (which only knows the approval id) finds the right
	// pending frame in O(1) instead of scanning every session.
	approvalIdx map[string]string

	// rev is bumped by every pushDirty: the UI compares it to skip the
	// transcript re-sync when a frame renders without a state mutation in
	// between (the idle-frame short-circuit).
	rev uint64

	// snapCache memoizes the last Get snapshot: the UI asks for the
	// active session several times per frame, and the snapshot's slice
	// copies cost more than the state changes. Keyed by (id, rev,
	// hostSkewMs) — skew shifts TurnStart without a rev bump.
	snapCacheID   string
	snapCacheRev  uint64
	snapCacheSkew int64
	snapCache     *Snapshot
}

// TurnEndTexter renders one turn-end toast line.
type TurnEndTexter func(*TurnEndInfo) string

// SetTurnEndTexter installs the toast renderer (nil for the built-in
// English copy).
func (s *Store) SetTurnEndTexter(f TurnEndTexter) {
	if f == nil {
		s.turnEndTexter.Store(nil)
		return
	}
	s.turnEndTexter.Store(&f)
}

func (s *Store) formatTurnEnd(i *TurnEndInfo) string {
	if p := s.turnEndTexter.Load(); p != nil {
		return (*p)(i)
	}
	return turnEndText(i)
}

// NewStore builds an empty store.
func NewStore(base string) *Store {
	return &Store{
		base:        base,
		sessions:    map[string]*Sess{},
		workspaces:  map[string]*protocol.WorkspaceView{},
		wsBind:      map[string]string{},
		archived:    map[string]bool{},
		modelWin:    map[string]int{},
		dirty:       make(chan struct{}, 64),
		notices:     make(chan Notice, 64),
		turnEnd:     make(chan *TurnEndInfo, 16),
		listed:      map[string]bool{},
		approvalIdx: map[string]string{},
	}
}

// sampleHostSkewLocked folds one host event into the clock-offset
// estimate (see hostSkewMs). Stamps too far from plausibility (a unit
// confusion, an epoch-less host) are ignored rather than poisoning the
// estimate.
func (s *Store) sampleHostSkewLocked(hostTime int64) {
	const (
		window  = 32
		saneGap = int64(12 * 60 * 60 * 1000) // ±12h
	)
	if hostTime <= 0 {
		return
	}
	d := time.Now().UnixMilli() - hostTime
	if d < -saneGap || d > saneGap {
		return
	}
	s.skewSamples = append(s.skewSamples, d)
	if len(s.skewSamples) > window {
		s.skewSamples = s.skewSamples[len(s.skewSamples)-window:]
	}
	s.hostSkewMs = s.skewSamples[0]
	for _, v := range s.skewSamples[1:] {
		if v < s.hostSkewMs {
			s.hostSkewMs = v
		}
	}
}

// ModelKey names a model in the context-window cache.
func ModelKey(provider, model string) string { return provider + "\x00" + model }

// ModelWindow returns a model's advertised context window, 0 when no
// source ever named one.
func (s *Store) ModelWindow(provider, model string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.modelWin[ModelKey(provider, model)]
}

// SetModelWindows merges a provider/model → context-window map (the
// settings catalog) into the cache; later sources win.
func (s *Store) SetModelWindows(wins map[string]int) {
	if len(wins) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.modelWin == nil {
		s.modelWin = map[string]int{}
	}
	for k, v := range wins {
		if v > 0 {
			s.modelWin[k] = v
		}
	}
	s.pushDirty()
}

// noteModelWindow remembers a window a frame advertised (s.mu held).
func (s *Store) noteModelWindow(provider, model string, win int) {
	if provider == "" || model == "" || win <= 0 {
		return
	}
	if s.modelWin == nil {
		s.modelWin = map[string]int{}
	}
	s.modelWin[ModelKey(provider, model)] = win
}

// Dirty yields a pulse on every state mutation (coalesced).
func (s *Store) Dirty() <-chan struct{} { return s.dirty }

// Notices yields toast/bell events.
func (s *Store) Notices() <-chan Notice { return s.notices }

// EndOfTurn yields turn-end events for any session (one-shot waiter).
func (s *Store) EndOfTurn() <-chan *TurnEndInfo { return s.turnEnd }

func (s *Store) pushDirty() {
	s.rev++
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

// Rev returns the mutation counter (one step per pushed dirty pulse);
// readers use it to tell "state moved since my last render" apart from
// idle frames without holding the render cache open.
func (s *Store) Rev() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rev
}

func (s *Store) pushNotice(n Notice) {
	// Host-shaped text (errors, reasons) arrives here from JSON: strip
	// control runes once at the ingress so no toast path can inject ANSI/VT
	// into the terminal.
	n.Text = textutil.StripTerminal(n.Text)
	select {
	case s.notices <- n:
	default:
	}
}

// BaseURL returns the configured server base.
func (s *Store) BaseURL() string { return s.base }

// Host returns the describe snapshot, if known.
func (s *Store) Host() *protocol.HostDescription {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.host
}

// Connected reports downlink health.
func (s *Store) Connected() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.connected
}

// SetConnected flips downlink health.
func (s *Store) SetConnected(up bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected != up {
		s.connected = up
		s.pushDirty()
	}
}

// SetHost stores the describe snapshot (stripped: G1 covers every host
// string entering store state, and the mirror feeds status prints too).
func (s *Store) SetHost(h *protocol.HostDescription) {
	if h != nil {
		h.Version = textutil.StripTerminal(h.Version)
		h.Cwd = textutil.StripTerminal(h.Cwd)
		h.Provider = textutil.StripTerminal(h.Provider)
		h.Model = textutil.StripTerminal(h.Model)
		h.Home = textutil.StripTerminal(h.Home)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.host = h
	s.pushDirty()
}

// maxSessions bounds the live session rows: a long run mints one Sess
// per event-bearing id (the roster re-baseline prunes the rest, but a
// stream-heavy session can outrun it). Past the cap, the oldest idle
// row (not active, not running) drops — its next event rebuilds it.
const maxSessions = 64

// Sess gets or registers one session row. Caller holds s.mu.
func (s *Store) Sess(id string) *Sess {
	st, ok := s.sessions[id]
	if !ok {
		st = &Sess{
			S:         &protocol.SessionSummary{SessionId: id},
			T:         NewTranscript(),
			proj:      map[string]projVal{},
			approvals: map[string]*ApprovalPend{},
			questions: map[string]*QuestionPend{},
		}
		s.sessions[id] = st
		s.order = append(s.order, id)
		for len(s.sessions) > maxSessions {
			evicted := false
			for _, oid := range s.order {
				if oid == id || oid == s.active || s.listed[oid] {
					continue
				}
				os := s.sessions[oid]
				if os == nil || os.Running || os.T.TurnActive {
					continue
				}
				delete(s.sessions, oid)
				s.dropApprovalIdxLocked(oid)
				evicted = true
				break
			}
			if !evicted {
				break // everything live: keep the over-cap rows
			}
			// Rebuild the order without the evicted id.
			kept := s.order[:0]
			for _, oid := range s.order {
				if _, ok := s.sessions[oid]; ok {
					kept = append(kept, oid)
				}
			}
			s.order = kept
			s.pushDirty() // a row vanished: the snapshot cache and the roster must move
		}
	}
	return st
}

// Order returns session ids in list order (updatedAt desc, as provided).
func (s *Store) Order() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.order))
	copy(out, s.order)
	return out
}

// Active returns the active session id ("" if none).
func (s *Store) Active() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.active
}

// SetActive switches the UI focus session.
func (s *Store) SetActive(id string) {
	changed := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		changed := false
		if old := s.active; old != id {
			if os := s.sessions[old]; os != nil {
				os.fresh = false
				// Evict the departed session's fold: only the active
				// session's items are rendered, and switching back reloads
				// the tail (selectSession's cmdLoadTail). Keeping every
				// visited fold made memory grow with sessions visited.
				// Skip a running/streaming fold — its in-flight turn must
				// not lose its assembly; it evicts when the turn settles.
				if !os.Running && !os.T.TurnActive && os.T.Streaming() == nil && len(os.T.Items) > 0 {
					os.T.Items = nil
					os.T.curItem = nil
					os.T.curItemIdx = -1
					os.T.curBlocks = map[int]*ABlock{}
					os.T.curOrder = nil
					os.T.openTools = map[string]*ToolBlock{}
					os.HasMore = true
				}
			}
			if st := s.sessions[id]; st != nil {
				st.fresh = false
			}
			s.active = id
			changed = true
			s.pushDirty()
		}
		return changed
	}()
	if changed {
		if p := s.activeChanged.Load(); p != nil {
			(*p)(id)
		}
	}
}

// ActiveChangedFn fires with the new focus id ("" when cleared).
type ActiveChangedFn func(id string)

// SetActiveChanged installs the focus-change hook (the app points the
// transcript follow stream at the focused session; nil detaches). It is
// read through an atomic pointer because the downlink may run while the
// UI swaps focus.
func (s *Store) SetActiveChanged(f ActiveChangedFn) {
	if f == nil {
		s.activeChanged.Store(nil)
		return
	}
	s.activeChanged.Store(&f)
}

// TouchActivity applies one activity push: the row's updatedAt moves to
// the newer stamp and the row surfaces toward the list head (the roster
// is updatedAt-descending; the new host reports activity between the
// session.list refreshes the legacy build relied on).
func (s *Store) TouchActivity(id string, updatedAt int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	if updatedAt <= st.S.UpdatedAt {
		return
	}
	st.S.UpdatedAt = updatedAt
	// The roster is updatedAt-descending: re-sort so the touched row
	// sits where its new stamp ranks (a peer with a newer stamp stays
	// ahead of it). Stable, so equal stamps keep their order.
	if i := s.indexOfOrder(id); i < 0 {
		s.order = append([]string{id}, s.order...)
	} else {
		s.order = s.resortOrder()
	}
	s.pushDirty()
}

// SetSessions rebaselines the roster from session.list.
// Titles/summaries refresh; per-session live state survives.
func (s *Store) SetSessions(items []protocol.SessionSummary) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rosterListed = true
	// The roster is the host's own (bounded) list: record its ids as
	// listed BEFORE registering the rows, so the cap eviction inside the
	// loop below cannot drop a row this rebuild has already placed in
	// newOrder (a dropped id left its fresh order entry dangling on a
	// deleted row — and resortOrder faults on one).
	alive := make(map[string]bool, len(items))
	for _, it := range items {
		alive[it.SessionId] = true
	}
	s.listed = alive
	newOrder := make([]string, 0, len(items))
	for _, it := range items {
		st := s.Sess(it.SessionId)
		cp := *st.S
		mergeSummary(&cp, &it)
		st.S = &cp
		// Re-baseline the authoritative liveness flag from the live list.
		// mergeSummary only rewrites the summary (st.S.Running); the store
		// flag st.Running — the one Snapshot exposes and the top bar /
		// running() read — must be re-baselined here too. The boot cache's
		// Running is stale-while-revalidate and this list is the
		// revalidation: a WS status frame fires only on change, so an idle
		// session the cache recorded as running would otherwise stay
		// "running" until a turn event that never comes.
		st.Running = it.Running
		// The roster row carries the session's projection baseline (the
		// history block shape, asOfSeq + values): decode it so titles,
		// permissions and context pressure are known the moment the
		// roster lands, without waiting for the per-session tail load.
		if len(it.Projections) > 0 {
			var pb protocol.ProjectionsBlock
			if err := json.Unmarshal(it.Projections, &pb); err == nil {
				applyProjectionValues(st, pb.AsOfSeq, pb.Values)
			}
		}
		newOrder = append(newOrder, it.SessionId)
	}
	// Drop rows the host no longer lists (they were removed).
	for id := range s.sessions {
		if !alive[id] {
			delete(s.sessions, id)
			s.dropApprovalIdxLocked(id)
		}
	}
	s.order = newOrder
	if s.active != "" {
		if !alive[s.active] {
			s.active = ""
		}
	}
	s.pushDirty()
}

func mergeSummary(dst, src *protocol.SessionSummary) {
	if src.SessionId != "" {
		dst.SessionId = src.SessionId
	}
	dst.UpdatedAt = src.UpdatedAt
	dst.Running = src.Running
	dst.Blank = src.Blank
	// G1: every host-authored display string passes the terminal strip at
	// ingress — identity fields (parent, origin, cwd, preset) included.
	dst.ParentSessionId = textutil.StripTerminal(src.ParentSessionId)
	dst.Origin = textutil.StripTerminal(src.Origin)
	dst.Cwd = textutil.StripTerminal(src.Cwd)
	dst.AgentPreset = textutil.StripTerminal(src.AgentPreset)
	dst.Projections = src.Projections
}

// applyProjectionValues seeds the projection state from a baseline block
// (the tail page or the roster row's projections): higher-seq-wins against
// live frames already applied, the same rule the wire contract uses for
// baselines. Title/goal/permissions/contextPressure decode through their
// write-through mirrors, like the live "title" event path.
func applyProjectionValues(st *Sess, seq int64, values map[string]json.RawMessage) {
	for k, v := range values {
		if pv, ok := st.proj[k]; ok && pv.Seq > seq {
			continue
		}
		st.proj[k] = projVal{Seq: seq, V: v}
		switch k {
		case "title":
			st.titleProj = decodeTitle(v)
		case "agentPreset":
			// The upgraded host carries the session preset here (its
			// roster rows have no top-level field): the summary value
			// feeds the /mode picker current mark and /new inheritance.
			var p string
			if json.Unmarshal(v, &p) == nil {
				st.S.AgentPreset = textutil.StripTerminal(p)
			}
		}
	}
	if pv, ok := st.proj["goal"]; ok {
		st.Goal = decodeGoal(pv.V)
	}
	if pv, ok := st.proj["permissions"]; ok {
		st.Permission = decodePermission(pv.V)
	}
	if pv, ok := st.proj["contextPressure"]; ok {
		st.CtxPressure = decodeContextPressure(pv.V)
	}
}

// setSummary applies f to a private copy of the session summary and
// republishes the pointer: snapshots taken earlier keep their immutable
// copy (the COW contract behind Snapshot.Summary).
func setSummary(st *Sess, f func(s *protocol.SessionSummary)) {
	cp := *st.S
	f(&cp)
	st.S = &cp
}

// TitleFor resolves the best-known title for a session.
func (s *Store) TitleFor(id string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.sessions[id]
	if st == nil {
		return ""
	}
	return s.titleLocked(st)
}

// decodeTitle decodes the "title" projection value (a JSON string).
func decodeTitle(v json.RawMessage) string {
	var t string
	if json.Unmarshal(v, &t) != nil {
		return ""
	}
	return textutil.StripTerminal(t)
}

// CtxModel is the transcript-header and top-bar read: the session's
// request-context model, resolved to the display name the model catalog
// advertises for it (the same face the model picker shows), falling back to
// the host default. Unlike Get it returns a plain string — no queue/job
// slice copies, no summary clone — so per-item render passes can ask for it
// cheaply.
func (s *Store) CtxModel(id string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if st := s.sessions[id]; st != nil && st.Ctx != nil && st.Ctx.Model != "" {
		return st.Models.DisplayName(st.Ctx.Provider, st.Ctx.Model)
	}
	// Host fallback: a resumed session may not have had a request/context
	// event yet, so its top bar answers from the host default — resolved
	// through the same catalog (the host's provider hint rides along).
	if s.host != nil && s.host.Model != "" {
		if st := s.sessions[id]; st != nil {
			return st.Models.DisplayName(s.host.Provider, s.host.Model)
		}
		return s.host.Model
	}
	return ""
}

// SetModels caches the session's advertised model catalog, or drops the
// cache when models is nil. The top bar's model readout resolves through it,
// so the fetch runs off the event loop and lands here.
func (s *Store) SetModels(id string, models *protocol.SessionModels) {
	if models != nil {
		models.Current.Provider = textutil.StripTerminal(models.Current.Provider)
		models.Current.Model = textutil.StripTerminal(models.Current.Model)
		models.Current.ReasoningEffort = textutil.StripTerminal(models.Current.ReasoningEffort)
		for gi := range models.Groups {
			g := &models.Groups[gi]
			g.Id = textutil.StripTerminal(g.Id)
			g.Name = textutil.StripTerminal(g.Name)
			for mi := range g.Models {
				m := &g.Models[mi]
				m.Id = textutil.StripTerminal(m.Id)
				m.Name = textutil.StripTerminal(m.Name)
				m.Description = textutil.StripTerminal(m.Description)
			}
		}
		for fi := range models.Failures {
			f := &models.Failures[fi]
			f.Id = textutil.StripTerminal(f.Id)
			f.Name = textutil.StripTerminal(f.Name)
			f.Message = textutil.StripTerminal(f.Message)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Sess(id).Models = models
	s.pushDirty()
}

// SummaryFor returns the stored summary (may be partial).
func (s *Store) SummaryFor(id string) *protocol.SessionSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.sessions[id]
	if st == nil {
		return nil
	}
	cp := *st.S
	return &cp
}

// LoadTail rebuilds the transcript from a history tail page and seeds
// the projection baseline. This is the re-baseline primitive after
// (re)connect.
//
// The rebuild gate is the page's own event coverage, not the projection
// cut: the baseline may sample ahead of the page's last event (a tail
// sample taken after the page snapshot), and a rebuild gated on it would
// drop events already applied live — which the follow stream's snapshot
// cursor marks as seen, so they never redeliver (a turn's final message
// vanishing on a mid-turn re-baseline). A page at or behind a live fold
// keeps the fold (higher-seq-wins, the same rule the wire contract uses
// for baselines); a fresh fold takes the page either way (history beats
// a blank board).
func (s *Store) LoadTail(id string, resp *protocol.HistoryResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	n := len(resp.Events)
	last := int64(0)
	if n > 0 {
		last = resp.Events[n-1].Event.Seq
	}
	cut := last
	if resp.Projections != nil && resp.Projections.AsOfSeq > cut {
		cut = resp.Projections.AsOfSeq
	}
	fresh := st.T.MaxSeq() == 0 || len(st.T.Items) == 0
	if fresh || last >= st.T.MaxSeq() {
		// A long turn spills past the tail page: the rebuilt fold may not
		// contain the current turn's turn/start. When the old fold knew
		// the start of the very turn the rebuilt fold is mid-way through
		// (or sees no turn number at all), carry it over so the elapsed
		// readout survives the re-baseline instead of resetting to 0s.
		oldAt, oldNum := st.T.TurnStartAt, st.T.TurnStartNum
		st.T = NewTranscript()
		for _, entry := range resp.Events {
			st.T.Apply(&entry.Event)
			if entry.Event.Type == "request/context" {
				// Side state the fold skips: adopt the newest window the
				// session history advertises so the context bar shows at
				// baseline, not only after a live turn.
				var d protocol.RequestContextData
				if json.Unmarshal(entry.Event.Data, &d) == nil {
					applyRequestContext(s, st, &d)
				}
			} else if entry.Event.Type == "model/selection" {
				// The committed switch, durable: a session that never ran
				// a turn since still reads the model it was switched to.
				var sel protocol.ModelSelection
				if json.Unmarshal(entry.Event.Data, &sel) == nil {
					applyModelSelectionState(st, &sel)
				}
			}
		}
		if oldAt > 0 && oldNum > 0 && st.T.TurnStartAt == 0 &&
			(st.T.curTurn == 0 || st.T.curTurn == oldNum) {
			st.T.TurnStartAt = oldAt
			st.T.TurnStartNum = oldNum
			if st.T.curTurn == 0 {
				st.T.curTurn = oldNum
			}
			// The turn may have ended inside the tail page, its duration
			// folded as 0 with the start lost: re-stamp that last row.
			if n := len(st.T.Items); n > 0 {
				if it := st.T.Items[n-1]; it.Kind == KindTurnEnd && it.TurnMs == 0 && it.Time > oldAt {
					it.TurnMs = it.Time - oldAt
				}
			}
		}
	}
	st.HasMore = resp.HasMore
	if resp.Projections != nil {
		applyProjectionValues(st, cut, resp.Projections.Values)
	}
	s.pushDirty()
}

// LoadOlder prepends an older history page.
func (s *Store) LoadOlder(id string, resp *protocol.HistoryResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	old := make([]*protocol.SessionEvent, len(resp.Events))
	for i, entry := range resp.Events {
		old[i] = &entry.Event
	}
	st.T.Prepend(old)
	st.HasMore = resp.HasMore
	s.pushDirty()
}

// Event applies one live session event. It returns whether it changed
// state and, for assistant/message events, the parsed token usage (the
// fold already decoded the payload; the usage recorder must not decode
// it again).
func (s *Store) Event(id string, ev *protocol.SessionEvent) (changed bool, usage *protocol.TokenUsage, gapSeq int64) {
	// Decode the side-state payloads before locking: Apply still decodes
	// its own payload, but the switch below then mutates under the lock
	// only, so readers wait on the fold, not on a second decode.
	var turnEnd *protocol.TurnEndEventData
	var todos *protocol.TodoWriteEventData
	var title *protocol.TitleEventData
	var goal *protocol.GoalChangeData
	var reqCtx *protocol.RequestContextData
	var modelSel *protocol.ModelSelection
	var planMode *map[string]any
	var preset *string
	switch ev.Type {
	case "turn/end":
		var d protocol.TurnEndEventData
		if json.Unmarshal(ev.Data, &d) == nil {
			turnEnd = &d
		}
	case "todo/write":
		var d protocol.TodoWriteEventData
		if json.Unmarshal(ev.Data, &d) == nil {
			todos = &d
		}
	case "session/title":
		var d protocol.TitleEventData
		if json.Unmarshal(ev.Data, &d) == nil {
			title = &d
		}
	case "goal/change":
		var d protocol.GoalChangeData
		if json.Unmarshal(ev.Data, &d) == nil {
			goal = &d
		}
	case "request/context":
		var d protocol.RequestContextData
		if json.Unmarshal(ev.Data, &d) == nil {
			reqCtx = &d
		}
	case "model/selection":
		var sel protocol.ModelSelection
		if json.Unmarshal(ev.Data, &sel) == nil {
			modelSel = &sel
		}
	case "plan/mode":
		var m map[string]any
		if json.Unmarshal(ev.Data, &m) == nil {
			planMode = &m
		}
	case "agent-preset/selected":
		var d struct {
			AgentPreset string `json:"agentPreset"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.AgentPreset != "" {
			preset = &d.AgentPreset
		}
	}
	s.mu.Lock()
	// defer: a panic in Apply must not strand the lock (the pump's
	// protect recovers the panic, but a lost Unlock freezes every
	// reader forever).
	defer s.mu.Unlock()
	st := s.Sess(id)
	if ev.Seq > 0 {
		// Sample at most once a second of host time: a chunk burst used
		// to fill the window in the first milliseconds, and every event
		// then paid the min-scan on the lock.
		if ev.Time-s.lastSkewHost >= 1000 {
			s.lastSkewHost = ev.Time
			s.sampleHostSkewLocked(ev.Time)
		}
	}
	before := len(st.T.Items)
	changed, usage = st.T.apply(ev, &applyDecoded{turnEnd: turnEnd, todos: todos})
	gapSeq = st.T.TakeGapLocked()
	if n := len(st.T.Items); n > transcriptItemCap {
		// A session that streams for days without a re-baseline must not
		// grow the fold (and its re-wrap passes) without bound: the oldest
		// fifth is dropped and the session keeps its older history on the
		// host (HasMore stays true — scrollback there re-reads by page).
		st.T.TrimOlder(n / 5)
		st.HasMore = true
	}
	// sideChanged marks a switch branch that wrote session state: the
	// snapshot cache keys on rev, so a mutation the fold did not also
	// make must bump it (a rename whose title event folds no item would
	// else keep serving the cached pre-rename snapshot).
	sideChanged := false
	switch ev.Type {
	case "turn/start":
		st.Running = true
		setSummary(st, func(s *protocol.SessionSummary) { s.Running = true })
		sideChanged = true
	case "turn/end":
		if turnEnd != nil {
			d := *turnEnd
			sideChanged = true
			// Some deployments never re-emit an authoritative running
			// state; settle locally unless the queue still holds
			// pending work (a later turn/start re-arms the flags).
			if len(st.Queue) == 0 {
				st.Running = false
				setSummary(st, func(s *protocol.SessionSummary) { s.Running = false })
			}
			info := &TurnEndInfo{Kind: textutil.StripTerminal(d.Reason.Kind), Reason: textutil.StripTerminal(d.Reason.ReasonText()), At: time.Now()}
			if ms := st.T.TurnStartAt; ms > 0 && info.Ms == 0 && ev.Time > ms {
				info.Ms = ev.Time - ms
			}
			info.In = st.T.TurnTokens.In
			info.Out = st.T.TurnTokens.Out
			info.Cache = st.T.TurnTokens.Cache
			if d.Reason.Error != nil {
				info.Error = textutil.StripTerminal(d.Reason.Error.Message)
			}
			st.flash = info
			info.Sess = id
			select {
			case s.turnEnd <- info:
			default:
			}
			if s.active == id {
				n := Notice{Level: turnEndLevel(d.Reason.Kind), Text: s.formatTurnEnd(info), Sess: id, Bell: true}
				s.pushNotice(n)
			} else {
				st.fresh = true
			}
		}
	case "todo/write":
		if todos != nil {
			d := *todos
			sideChanged = true
			for i := range d.Todos {
				d.Todos[i].Content = textutil.StripTerminal(d.Todos[i].Content)
			}
			st.Todos = d.Todos
		}
	case "session/title":
		if title != nil && title.Title != "" {
			st.title = textutil.StripTerminal(title.Title)
			sideChanged = true
		}
	case "goal/change":
		if goal != nil {
			d := *goal
			sideChanged = true
			if d.Goal != nil {
				d.Goal.Objective = textutil.StripTerminal(d.Goal.Objective)
				st.Goal = &protocol.GoalProjected{Goal: d.Goal, RoundsStarted: d.RoundsStarted}
			} else {
				st.Goal = nil
			}
		}
	case "request/context":
		if reqCtx != nil {
			applyRequestContext(s, st, reqCtx)
			sideChanged = true
		}
	case "model/selection":
		// The host records the committed switch as a durable event (its
		// catalog "current" is the host-global default, not this session's
		// pick), so every client converges on the model it runs.
		if modelSel != nil {
			applyModelSelectionState(st, modelSel)
			sideChanged = true
		}
	case "plan/mode":
		if planMode != nil {
			st.PlanMode = planModeOn(*planMode)
			sideChanged = true
		}
	case "agent-preset/selected":
		// The host re-emits the committed switch (blank-session mode
		// change) as a session event so every client converges on the
		// mode the session actually runs.
		if preset != nil {
			st.S.AgentPreset = textutil.StripTerminal(*preset)
			sideChanged = true
		}
	}
	if changed || sideChanged {
		s.pushDirty()
	}
	return changed || before != len(st.T.Items), usage, gapSeq
}

// transcriptItemCap bounds one session's live fold; re-baselines rebuild
// from the tail page, so only never-reconnecting streams reach it.
const transcriptItemCap = 50_000

// Chunk folds one pre-decoded streaming delta (the re-emit layer's
// synthetic assistant/chunk frames carry the decoded chunk: no JSON on
// the hot path, no usage, no gaps).
func (s *Store) Chunk(id string, turn, step int, when int64, c *protocol.StreamChunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	st.T.Chunk(turn, step, when, c)
	if n := len(st.T.Items); n > transcriptItemCap {
		st.T.TrimOlder(n / 5)
		st.HasMore = true
	}
	s.pushDirty()
}

// UserMessageReconcile replaces the optimistic echo for a prompt rpcId.
func (s *Store) UserMessageReconcile(id, rpcId string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.sessions[id]; st != nil && rpcId != "" {
		st.T.ReconcileEcho(rpcId)
		s.pushDirty()
	}
}

// PromptSent records the optimistic echo of a submitted prompt.
func (s *Store) PromptSent(id, text, rpcId string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	st.T.AddPendingUser(text, rpcId, time.Now().UnixMilli())
	s.pushDirty()
}

// PromptCommand settles a prompt that turned out to be a slash command (no
// user/message event will arrive for it).
func (s *Store) PromptCommand(id, rpcId string, res *protocol.PromptResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	st.T.ReconcileEcho(rpcId)
	if res != nil && res.Command != nil && res.Command.Text != "" {
		st.T.Items = append(st.T.Items, st.T.stamp(&Item{
			Kind: KindNote, Time: time.Now().UnixMilli(),
			Note: "command: " + textutil.StripTerminal(res.Command.Text),
		}))
	}
	s.pushDirty()
}

// MuxQueue stores an authoritative inbox snapshot.
func (s *Store) MuxQueue(id string, items []protocol.QueuedInboxItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	for i := range items {
		for j := range items[i].Message.Content {
			items[i].Message.Content[j].Text = textutil.StripTerminal(items[i].Message.Content[j].Text)
			items[i].Message.Content[j].Name = textutil.StripTerminal(items[i].Message.Content[j].Name)
		}
	}
	st.Queue = items
	if len(items) > 0 {
		st.Running = true // pending work implies an active queue
	}
	s.pushDirty()
}

// MuxJobs stores an authoritative job snapshot.
func (s *Store) MuxJobs(id string, jobs []protocol.JobView) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	for i := range jobs {
		jobs[i].Label = textutil.StripTerminal(jobs[i].Label)
		jobs[i].Detail = textutil.StripTerminal(jobs[i].Detail)
	}
	st.Jobs = jobs
	s.pushDirty()
}

// ProjValue returns one stored projection value (nil when the session
// or key is unknown).
func (s *Store) ProjValue(id, key string) json.RawMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.sessions[id]
	if st == nil {
		return nil
	}
	if pv, ok := st.proj[key]; ok {
		return pv.V
	}
	return nil
}

// MuxProjection stores one projection value under higher-seq-wins.
func (s *Store) MuxProjection(id, key string, seq int64, value json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	pv, ok := st.proj[key]
	if ok && pv.Seq > seq {
		return
	}
	st.proj[key] = projVal{Seq: seq, V: value}
	if key == "goal" {
		st.Goal = decodeGoal(value)
	}
	if key == "permissions" {
		st.Permission = decodePermission(value)
	}
	if key == "title" {
		st.titleProj = decodeTitle(value)
	}
	if key == "contextPressure" {
		st.CtxPressure = decodeContextPressure(value)
	}
	s.pushDirty()
}

// TakeGapLocked reports and clears a pending stream gap: the seq the
// gap opened behind (0 = no gap). Callers hold s.mu.
func (t *Transcript) TakeGapLocked() int64 {
	if !t.gapSeen {
		return 0
	}
	g := t.gapBefore
	t.gapSeen, t.gapBefore = false, 0
	return g
}

// MergeTail folds a re-fetched history page into a live fold to repair a
// stream gap without a full re-baseline: page events behind the watermark
// that produced no item here merge in (Prepend), page events past it apply
// in order. Events whose seq already backs a published item are dropped:
// the overlap between the tail page and the live-applied range is
// expected, and re-folding applied events duplicated rows and double
// counted the totals. It returns a fresh gap seq when the page itself
// skips, i.e. the merge could not close the hole.
func (s *Store) MergeTail(id string, resp *protocol.HistoryResponse) (gapSeq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	max := st.T.MaxSeq()
	known := make(map[int64]struct{}, len(st.T.Items))
	for _, it := range st.T.Items {
		if it != nil && it.Seq > 0 {
			known[it.Seq] = struct{}{}
		}
	}
	var older []*protocol.SessionEvent
	for i := range resp.Events {
		ev := &resp.Events[i].Event
		if ev.Seq <= max {
			if _, dup := known[ev.Seq]; !dup || ev.Seq <= 0 {
				older = append(older, ev)
			}
		}
	}
	if len(older) > 0 {
		st.T.Prepend(older)
	}
	for i := range resp.Events {
		ev := &resp.Events[i].Event
		if ev.Seq > max {
			st.T.Apply(ev)
			if g := st.T.TakeGapLocked(); g > 0 {
				gapSeq = g
			}
		}
	}
	s.pushDirty()
	return gapSeq
}

// Subscribed records the per-session stream baseline (lastSeq watermark).
func (s *Store) Subscribed(id string, lastSeq int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	if lastSeq > st.T.MaxSeq() {
		st.T.noteSeq(lastSeq, 0)
	}
}

// HostFrame applies one host-stream frame.
func (s *Store) HostFrame(f *protocol.HostFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch f.Type {
	case protocol.FHostSessionAdded:
		st := s.Sess(f.SessionId)
		setSummary(st, func(s *protocol.SessionSummary) {
			s.Blank = f.Blank
			s.Cwd = f.Cwd
			s.AgentPreset = f.AgentPreset
			s.Origin = f.Origin
			s.ParentSessionId = f.ParentSessionId
		})
		if existing := s.indexOfOrder(f.SessionId); existing < 0 {
			s.order = append(s.order, f.SessionId)
		}
		s.pushDirty()
	case protocol.FHostSessionRemoved:
		delete(s.sessions, f.SessionId)
		delete(s.listed, f.SessionId)
		s.dropApprovalIdxLocked(f.SessionId)
		delete(s.wsBind, f.SessionId)
		if i := s.indexOfOrder(f.SessionId); i >= 0 {
			s.order = append(s.order[:i], s.order[i+1:]...)
		}
		if s.active == f.SessionId {
			s.active = ""
		}
		s.pushDirty()
	case protocol.FHostSessionStatus:
		st := s.Sess(f.SessionId)
		st.Running = f.Running
		setSummary(st, func(s *protocol.SessionSummary) {
			s.Running = f.Running
			if f.Running {
				s.Blank = false
			}
		})
		if i := s.indexOfOrder(f.SessionId); i < 0 {
			s.order = append(s.order, f.SessionId)
		}
		if s.active != f.SessionId {
			st.fresh = st.fresh || f.Running
		}
		s.pushDirty()
	case protocol.FHostAgentError:
		st := s.Sess(f.SessionId)
		st.Running = false
		s.pushNotice(Notice{Level: "err", Text: "agent error: " + f.Message, Sess: f.SessionId, Bell: s.active == f.SessionId})
		s.pushDirty()
	case protocol.FHostWorkspaceChanged:
		var v protocol.WorkspaceView
		if err := json.Unmarshal(f.Workspace, &v); err == nil && v.WorkspaceId != "" {
			s.workspaceUpsertLocked(&v)
			s.pushDirty()
		}
	case protocol.FHostWorkspaceRemoved:
		if s.workspaceRemoveLocked(f.WorkspaceId) {
			s.pushDirty()
		}
	case protocol.FHostOrderChanged:
		if s.workspaceOrderLocked(f.WorkspaceIds) {
			s.pushDirty()
		}
	case protocol.FHostArchived:
		if s.archivedSetLocked(f.ArchivedSessionIds) {
			s.pushDirty()
		}
	}
}

// ---- workspace registry -------------------------------------------------------

// SetWorkspaces rebaselines the registry from workspace.list: workspaces in
// durable display order plus the registry-global archive set.
func (s *Store) SetWorkspaces(items []protocol.WorkspaceView, archived []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workspaces = map[string]*protocol.WorkspaceView{}
	s.wsOrder = nil
	for i := range items {
		w := items[i]
		if w.WorkspaceId == "" {
			continue
		}
		w.Title = textutil.StripTerminal(w.Title)
		w.Path = textutil.StripTerminal(w.Path)
		s.workspaces[w.WorkspaceId] = &w
		s.wsOrder = append(s.wsOrder, w.WorkspaceId)
	}
	s.archivedSetLocked(archived)
	s.wsListed = true
	// The rebaseline is complete: a binding whose workspace the host no
	// longer lists is stale (the session ungrouped or the workspace
	// deleted on another client).
	for sid, wid := range s.wsBind {
		if _, ok := s.workspaces[wid]; !ok {
			delete(s.wsBind, sid)
		}
	}
	s.pushDirty()
}

// WorkspaceUpsert installs or updates one host view (host/workspace-changed
// pushes the full row; the client upserts).
func (s *Store) WorkspaceUpsert(v *protocol.WorkspaceView) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workspaceUpsertLocked(v)
	s.pushDirty()
}

// WorkspaceRemove drops one registry row (host/workspace-removed).
func (s *Store) WorkspaceRemove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workspaceRemoveLocked(id) {
		s.pushDirty()
	}
}

// WorkspaceOrderChanged installs a complete durable display order (pushed
// whole by host/workspace-order-changed).
func (s *Store) WorkspaceOrderChanged(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.workspaceOrderLocked(ids) {
		s.pushDirty()
	}
}

// ArchivedChanged installs the registry-global archive set (complete push).
func (s *Store) ArchivedChanged(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.archivedSetLocked(ids) {
		s.pushDirty()
	}
}

func (s *Store) workspaceUpsertLocked(v *protocol.WorkspaceView) {
	if v.WorkspaceId == "" {
		return
	}
	v.Title = textutil.StripTerminal(v.Title)
	v.Path = textutil.StripTerminal(v.Path)
	if _, ok := s.workspaces[v.WorkspaceId]; !ok {
		s.wsOrder = append(s.wsOrder, v.WorkspaceId)
	}
	s.workspaces[v.WorkspaceId] = v
}

func (s *Store) workspaceRemoveLocked(id string) (changed bool) {
	if _, ok := s.workspaces[id]; !ok {
		return false
	}
	delete(s.workspaces, id)
	s.wsOrder = removeStr(s.wsOrder, id)
	for sid, wid := range s.wsBind {
		if wid == id {
			delete(s.wsBind, sid)
		}
	}
	return true
}

func (s *Store) workspaceOrderLocked(ids []string) bool {
	kept := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if _, ok := s.workspaces[id]; ok && !seen[id] {
			kept = append(kept, id)
			seen[id] = true
		}
	}
	if strings.Join(kept, "\x01") == strings.Join(s.wsOrder, "\x01") {
		return false
	}
	s.wsOrder = kept
	return true
}

func (s *Store) archivedSetLocked(ids []string) bool {
	next := archivedOf(ids)
	if setsEqual(s.archived, next) {
		return false
	}
	s.archived = next
	return true
}

func setsEqual(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func archivedOf(ids []string) map[string]bool {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func removeStr(xs []string, v string) []string {
	out := xs[:0]
	for _, x := range xs {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// Workspaces returns the registry in durable display order (copies).
func (s *Store) Workspaces() []protocol.WorkspaceView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]protocol.WorkspaceView, 0, len(s.wsOrder))
	for _, id := range s.wsOrder {
		if w, ok := s.workspaces[id]; ok {
			out = append(out, *w)
		}
	}
	return out
}

// WorkspacesBaselined reports whether workspace.list has answered once.
func (s *Store) WorkspacesBaselined() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.wsListed
}

// WorkspacesReady reports whether the registry is known from ANY source:
// the live baseline or the boot cache (stale-while-revalidate at boot).
func (s *Store) WorkspacesReady() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.wsListed || s.wsCashed
}

// RosterBaselined reports whether session.list has answered once — the
// boot auto-pick gates on it (the host probe lands before the roster,
// and picking against an empty roster would always mint a fresh
// session).
func (s *Store) RosterBaselined() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rosterListed
}

// RosterReady reports whether the roster is known from ANY source: the
// live baseline or the boot cache. The boot auto-pick gates on it so the
// chrome (top bar, status bar) serves the previous boot's names
// immediately while the live session.list (expensive on large hosts)
// re-baselines in the background.
func (s *Store) RosterReady() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rosterListed || s.rosterCashed
}

// CacheRow is one persisted roster row (the boot cache's stale-while-
// revalidate source). Cwd is the FULL path (shortCwd would break the
// workspace path match); Title is the decoded title projection.
type CacheRow struct {
	Id        string
	UpdatedAt int64
	Running   bool
	Blank     bool
	Parent    string
	Origin    string
	Cwd       string
	Mode      string
	Title     string
}

// CacheRoster installs the previously persisted roster at boot: the chrome
// (top bar title, status bar workspace chip, session window) serves the
// previous boot's names immediately while the live session.list re-baselines
// (SetSessions overwrites row by row and drops removed sessions). It is a
// no-op once any live row exists. Returns true when it installed.
func (s *Store) CacheRoster(rows []CacheRow) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rosterListed || len(s.order) > 0 {
		return false
	}
	// The persisted roster is a former SetSessions baseline: its ids
	// count as listed (the live list replaces the set at first sync).
	listed := make(map[string]bool, len(rows))
	for _, r := range rows {
		listed[r.Id] = true
	}
	s.listed = listed
	for _, r := range rows {
		if r.Id == "" {
			continue
		}
		st := s.Sess(r.Id)
		st.S.UpdatedAt = r.UpdatedAt
		st.S.Running = r.Running
		st.Running = r.Running
		st.S.Blank = r.Blank
		st.S.ParentSessionId = textutil.StripTerminal(r.Parent)
		st.S.Origin = textutil.StripTerminal(r.Origin)
		st.S.Cwd = textutil.StripTerminal(r.Cwd)
		st.S.AgentPreset = textutil.StripTerminal(r.Mode)
		// The cached title sits at EVENT level (not the projection mirror):
		// anything live — a title event or a re-baselined projection — is
		// newer than the previous boot by definition and must win.
		if r.Title != "" {
			st.title = textutil.StripTerminal(r.Title)
		}
	}
	s.rosterCashed = true
	s.pushDirty()
	return true
}

// CacheWorkspaces installs the previously persisted workspace registry at
// boot (same stale-while-revalidate role; SetWorkspaces overwrites it).
// Returns true when it installed.
func (s *Store) CacheWorkspaces(items []protocol.WorkspaceView, archived []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wsListed || len(s.workspaces) > 0 {
		return false
	}
	for i := range items {
		w := items[i]
		if w.WorkspaceId == "" {
			continue
		}
		w.Title = textutil.StripTerminal(w.Title)
		w.Path = textutil.StripTerminal(w.Path)
		s.workspaces[w.WorkspaceId] = &w
		s.wsOrder = append(s.wsOrder, w.WorkspaceId)
	}
	s.archivedSetLocked(archived)
	s.wsCashed = true
	s.pushDirty()
	return true
}

// CacheData snapshots the current roster and registry for persistence
// (the app writes the previous boot's names to disk once the live
// baselines land, so the NEXT boot starts warm).
func (s *Store) CacheData() (rows []CacheRow, ws []protocol.WorkspaceView, archived []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows = make([]CacheRow, 0, len(s.order))
	for _, id := range s.order {
		st := s.sessions[id]
		if st == nil || s.archived[id] {
			continue
		}
		rows = append(rows, CacheRow{
			Id: st.S.SessionId, UpdatedAt: st.S.UpdatedAt, Running: st.Running,
			Blank: st.S.Blank, Parent: st.S.ParentSessionId, Origin: st.S.Origin,
			Cwd: st.S.Cwd, Mode: st.S.AgentPreset, Title: s.titleLocked(st),
		})
	}
	ws = make([]protocol.WorkspaceView, 0, len(s.wsOrder))
	for _, wid := range s.wsOrder {
		if w := s.workspaces[wid]; w != nil {
			ws = append(ws, *w)
		}
	}
	archived = make([]string, 0, len(s.archived))
	for id := range s.archived {
		archived = append(archived, id)
	}
	return rows, ws, archived
}

// ArchivedIDs returns the registry-global archive set.
func (s *Store) ArchivedIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.archived))
	for id := range s.archived {
		out = append(out, id)
	}
	return out
}

// IsArchived reports whether one session sits in the archive set.
func (s *Store) IsArchived(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.archived[id]
}

// WorkspaceForSession resolves the workspace a session belongs to: its
// workspace's session account first, then the cwd path match (a session
// created over a registered directory before the account frame lands).
func (s *Store) WorkspaceForSession(id string) *protocol.WorkspaceView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	w := s.workspaceForSessionLocked(id)
	if w == nil {
		return nil
	}
	c := *w
	return &c
}

func (s *Store) workspaceForSessionLocked(id string) *protocol.WorkspaceView {
	// The creation-time binding is authoritative: it is set when the
	// session is minted into (or moved to) a workspace, before the
	// registry row's session account lists the id.
	if wid, ok := s.wsBind[id]; ok {
		if w := s.workspaces[wid]; w != nil {
			return w
		}
	}
	for _, wid := range s.wsOrder {
		w := s.workspaces[wid]
		if w == nil {
			continue
		}
		for _, sid := range w.SessionIds {
			if sid == id {
				return w
			}
		}
	}
	if st := s.sessions[id]; st != nil && st.S.Cwd != "" {
		for _, wid := range s.wsOrder {
			w := s.workspaces[wid]
			if w != nil && samePath(w.Path, st.S.Cwd) {
				return w
			}
		}
	}
	return nil
}

// WorkspaceByID returns one registry row ("" id: nil).
func (s *Store) WorkspaceByID(id string) *protocol.WorkspaceView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	w := s.workspaces[id]
	if w == nil {
		return nil
	}
	c := *w
	return &c
}

// SeedCwd records a freshly created session's cwd before the first roster
// refresh lands it (so workspace grouping resolves immediately). Returns
// true when the seed changed state.
func (s *Store) SeedCwd(id, cwd string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.sessions[id]
	if !ok || cwd == "" || st.S.Cwd != "" {
		return false
	}
	st.S.Cwd = cwd
	s.pushDirty()
	return true
}

// SeedWorkspace records the workspace a freshly created (or re-attached)
// session belongs to, before the registry row's session account lists the
// id: workspaceForSessionLocked consults the binding first, so the status
// bar chip resolves immediately on the switch that minted the session.
func (s *Store) SeedWorkspace(sid, wsID string) {
	if sid == "" || wsID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wsBind[sid] == wsID {
		return
	}
	s.wsBind[sid] = wsID
	s.pushDirty()
}

// WorkspaceForPath resolves a registered workspace by directory path.
func (s *Store) WorkspaceForPath(p string) *protocol.WorkspaceView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var hit *protocol.WorkspaceView
	for _, wid := range s.wsOrder {
		w := s.workspaces[wid]
		if w != nil && samePath(w.Path, p) {
			hit = w
			break
		}
	}
	if hit == nil {
		return nil
	}
	c := *hit
	return &c
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return path.Clean(a) == path.Clean(b)
}

// ApprovalRequested parks an answerable approval frame.
func (s *Store) ApprovalRequested(id, rpcId, approvalId, toolName, callId, reason, args string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	st.approvals[rpcId] = &ApprovalPend{RpcId: rpcId, SessionId: id, ApprovalId: approvalId, ToolName: textutil.StripTerminal(toolName), CallId: callId, Reason: textutil.StripTerminal(reason), Args: args}
	if approvalId != "" {
		s.approvalIdx[approvalId] = id
	}
	s.pushDirty()
}

// dropApprovalIdxLocked forgets the index entries of one (removed) session.
func (s *Store) dropApprovalIdxLocked(id string) {
	for aid, sid := range s.approvalIdx {
		if sid == id {
			delete(s.approvalIdx, aid)
		}
	}
}

// ApprovalResolved clears the pending frame matched by approvalId (the
// resolved frame carries the stable approval id, not the answerable rpcId).
func (s *Store) ApprovalResolved(approvalId, outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sid := s.approvalIdx[approvalId]
	if sid != "" {
		if st := s.sessions[sid]; st != nil {
			for rpcId, a := range st.approvals {
				if a.ApprovalId == approvalId {
					delete(st.approvals, rpcId)
					s.pushNotice(Notice{Level: "info", Text: "tool " + a.ToolName + ": " + outcome, Sess: st.S.SessionId})
					s.pushDirty()
				}
			}
		}
		delete(s.approvalIdx, approvalId)
	} else {
		// No index entry (an event predating it, or a lost asked side):
		// the full scan still settles it.
		for _, st := range s.sessions {
			for rpcId, a := range st.approvals {
				if a.ApprovalId == approvalId {
					delete(st.approvals, rpcId)
					s.pushNotice(Notice{Level: "info", Text: "tool " + a.ToolName + ": " + outcome, Sess: st.S.SessionId})
					s.pushDirty()
				}
			}
		}
	}
}

// QuestionRequested parks an answerable question batch. One batch per
// session at a time (the host blocks its turn on the ask): a fresh park
// retires the previous one, so a re-ask after a reconnect cannot leave
// the dead epoch's batch shadowing the live one.
func (s *Store) QuestionRequested(id, rpcId string, qs []protocol.QuestionItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.Sess(id)
	for i := range qs {
		qs[i].Question = textutil.StripTerminal(qs[i].Question)
		qs[i].Detail = textutil.StripTerminal(qs[i].Detail)
		qs[i].Header = textutil.StripTerminal(qs[i].Header)
		for j := range qs[i].Options {
			qs[i].Options[j].Label = textutil.StripTerminal(qs[i].Options[j].Label)
			qs[i].Options[j].Description = textutil.StripTerminal(qs[i].Options[j].Description)
		}
		if qs[i].Intent != nil {
			qs[i].Intent.Kind = textutil.StripTerminal(qs[i].Intent.Kind)
			qs[i].Intent.Approve = textutil.StripTerminal(qs[i].Intent.Approve)
		}
	}
	for old, qp := range st.questions {
		if old != rpcId && qp.SessionId == id {
			delete(st.questions, old)
		}
	}
	st.questions[rpcId] = &QuestionPend{RpcId: rpcId, SessionId: id, Questions: qs}
	s.pushDirty()
}

// QuestionsCleared drops a session's parked questions and approvals when
// its turn is cancelled: the new dialect publishes no question/resolved
// frame, so without this a parked ask stays answerable forever after the
// host has abandoned it (the strip keeps claiming "question waiting" and
// the phantom popup hides the real approval gate).
func (s *Store) QuestionsCleared(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.sessions[id]
	if !ok || (len(st.questions) == 0 && len(st.approvals) == 0) {
		return
	}
	st.questions = map[string]*QuestionPend{}
	st.approvals = map[string]*ApprovalPend{}
	s.dropApprovalIdxLocked(id)
	s.pushDirty()
}

// QuestionResolved clears the pending batch.
func (s *Store) QuestionResolved(rpcId, outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.findQuestion(rpcId)
	if st != nil {
		delete(st.questions, rpcId)
		s.pushNotice(Notice{Level: "info", Text: "question " + outcome, Sess: st.S.SessionId})
		s.pushDirty()
	}
}

func (s *Store) findQuestion(rpcId string) *Sess {
	for _, st := range s.sessions {
		if _, ok := st.questions[rpcId]; ok {
			return st
		}
	}
	return nil
}

func (s *Store) indexOfOrder(id string) int {
	for i, x := range s.order {
		if x == id {
			return i
		}
	}
	return -1
}

// resortOrder re-sorts the roster updatedAt-descending (stable for equal
// stamps). Callers hold s.mu.
func (s *Store) resortOrder() []string {
	sort.SliceStable(s.order, func(i, j int) bool {
		a, b := s.sessions[s.order[i]], s.sessions[s.order[j]]
		if a == nil || b == nil {
			return a != nil // a dangling id sorts last, never faults
		}
		return a.S.UpdatedAt > b.S.UpdatedAt
	})
	return s.order
}

// Snapshot is the UI-facing read of one session; callers hold no references
// after it returns: the items/queue slices are copied, and every struct
// pointer it exposes is COW-owned by the store — published, then only
// ever replaced, never mutated in place (see setSummary and the fold's
// replaceItem/removeItem).
type Snapshot struct {
	Id         string
	Summary    *protocol.SessionSummary
	Items      []*Item
	Streaming  *Item // the in-flight item (its Usage: the live preview)
	Running    bool
	TurnActive bool
	TurnStart  time.Time
	TurnTok    TurnTokens
	Totals     TurnTokens  // session-lifetime usage mirror (tokens readout)
	Recent     []GenSample // the rolling generation samples (t/s readout)
	// ClockOffsetMs shifts host-epoch stamps (Recent samples, job times)
	// onto the local render clock: local = host + ClockOffsetMs.
	ClockOffsetMs int64
	Todos         []protocol.TodoItem
	Goal          *protocol.GoalProjected
	Permission    *protocol.PermissionProjection
	PlanMode      bool
	Ctx           *protocol.RequestContextData
	CtxPressure   *ContextPressure
	ModelSel      *protocol.ModelSelection
	Queue         []protocol.QueuedInboxItem
	Jobs          []protocol.JobView
	HasMore       bool
	Approvals     []*ApprovalPend
	Questions     []*QuestionPend
	Flash         *TurnEndInfo
	Fresh         bool
	Title         string
}

// Get returns a point-in-time snapshot of one session. Repeated calls
// for the same session without an intervening state change return the
// cached snapshot (readers must not mutate it). Lock (not RLock): the
// cache write below is shared state.
func (s *Store) Get(id string) *Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snapCache != nil && s.snapCacheID == id && s.snapCacheRev == s.rev && s.snapCacheSkew == s.hostSkewMs {
		return s.snapCache
	}
	st := s.sessions[id]
	if st == nil {
		return nil
	}
	// A zero TurnStartAt is "no turn/start in view" (a re-baseline tail
	// that predates it), NOT 1970-01-01: keep the true zero time so the
	// IsZero guards in the readouts hold.
	var turnStart time.Time
	if st.T.TurnStartAt > 0 {
		turnStart = time.UnixMilli(st.T.TurnStartAt + s.hostSkewMs) // local basis
	}
	snap := &Snapshot{
		Id: id, Summary: st.S, Items: st.T.Items, Streaming: st.T.Streaming(),
		Running: st.Running, TurnActive: st.T.TurnActive,
		TurnStart: turnStart, TurnTok: st.T.TurnTokens, Totals: st.T.Totals,
		Recent:        append([]GenSample(nil), st.T.Recent...),
		ClockOffsetMs: s.hostSkewMs,
		Todos:         append([]protocol.TodoItem(nil), st.Todos...),
		Goal:          st.Goal, Permission: st.Permission, PlanMode: st.PlanMode,
		Ctx: st.Ctx, CtxPressure: st.CtxPressure, ModelSel: st.ModelSel,
		Queue:   append([]protocol.QueuedInboxItem(nil), st.Queue...),
		Jobs:    append([]protocol.JobView(nil), st.Jobs...),
		HasMore: st.HasMore, Flash: st.flash, Fresh: st.fresh,
		Title: s.titleLocked(st),
	}
	for _, a := range st.approvals {
		snap.Approvals = append(snap.Approvals, a)
	}
	for _, q := range st.questions {
		snap.Questions = append(snap.Questions, q)
	}
	s.snapCacheID, s.snapCacheRev, s.snapCacheSkew, s.snapCache = id, s.rev, s.hostSkewMs, snap
	return snap
}

// titleLocked resolves the title without JSON: the "title" projection is
// decoded once when it is written (titleProj), so the hot per-frame title
// reads are a plain string lookup.
func (s *Store) titleLocked(st *Sess) string {
	if st.titleProj != "" {
		return st.titleProj
	}
	return st.title
}

// RosterForList returns list rows in order with resolved titles.
type Row struct {
	Id        string
	UpdatedAt int64
	Running   bool
	Blank     bool
	Title     string
	Cwd       string
	Parent    string
	Origin    string // "subagent" for delegated child sessions ("" otherwise)
	Fresh     bool
	// Mode is the agent preset the session runs ("" when the deployment
	// composes no presets, so the label stays off).
	Mode string
	// WsID / WsTitle name the workspace the session belongs to ("",
	// ungrouped, when the registry knows it by neither account nor path).
	WsID    string
	WsTitle string
}

// Roster returns the ordered session list. Archived sessions hide from the
// grouping surfaces (the web sidebar rule) and with them from the roster.
func (s *Store) Roster() []Row {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows := make([]Row, 0, len(s.order))
	for _, id := range s.order {
		st := s.sessions[id]
		if st == nil || s.archived[id] {
			continue
		}
		rows = append(rows, s.rowLocked(st))
	}
	return rows
}

func (s *Store) rowLocked(st *Sess) Row {
	r := Row{
		Id: st.S.SessionId, UpdatedAt: st.S.UpdatedAt, Running: st.Running,
		Blank: st.S.Blank, Title: s.titleLocked(st), Cwd: shortCwd(st.S.Cwd),
		Parent: st.S.ParentSessionId, Origin: st.S.Origin,
		Fresh: st.fresh, Mode: st.S.AgentPreset,
	}
	if w := s.workspaceForSessionLocked(r.Id); w != nil {
		r.WsID, r.WsTitle = w.WorkspaceId, w.Title
	}
	return r
}

// SideRow is one rendered row of the grouped session list: a workspace
// header line or an indented session row (flat rows when the registry is
// empty).
type SideRow struct {
	Header bool
	Title  string // header: workspace title (or "ungrouped")
	Path   string // header: the workspace directory path
	Row    Row    // session rows only
}

// Side returns the sidebar layout: workspace groups (registry display
// order, sessions in the workspace's manual account order) over an
// ungrouped tail, or the flat roster while no workspace is registered.
func (s *Store) Side() []SideRow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sideLocked()
}

func (s *Store) sideLocked() []SideRow {
	var out []SideRow
	if len(s.workspaces) == 0 {
		for _, id := range s.order {
			if st := s.sessions[id]; st != nil && !s.archived[id] {
				out = append(out, SideRow{Row: s.rowLocked(st)})
			}
		}
		return out
	}
	claimed := map[string]bool{}
	for _, wid := range s.wsOrder {
		w := s.workspaces[wid]
		if w == nil {
			continue
		}
		title := w.Title
		if title == "" {
			title = w.Path
		}
		out = append(out, SideRow{Header: true, Title: title, Path: w.Path})
		for _, sid := range w.SessionIds {
			if st := s.sessions[sid]; st != nil && !s.archived[sid] {
				claimed[sid] = true
				out = append(out, SideRow{Row: s.rowLocked(st)})
			}
		}
	}
	var un []Row
	for _, id := range s.order {
		if claimed[id] || s.archived[id] {
			continue
		}
		if st := s.sessions[id]; st != nil {
			un = append(un, s.rowLocked(st))
		}
	}
	if len(un) > 0 {
		out = append(out, SideRow{Header: true, Title: "ungrouped"})
		for _, r := range un {
			out = append(out, SideRow{Row: r})
		}
	}
	return out
}

// SideIDs returns session ids in sidebar display order (the [ / ] cycle).
func (s *Store) SideIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, r := range s.sideLocked() {
		if !r.Header {
			out = append(out, r.Row.Id)
		}
	}
	return out
}

// CurrentSide returns the session list scoped to the workspace that owns
// id (the session window's scope): one workspace group — header plus the
// workspace's sessions in account order — when the session is accounted
// to a workspace, and the full Side() roster otherwise (no session, or
// one the workspace rosters do not carry — a cwd-only attach — where
// scoping would hide the current session from its own window).
func (s *Store) CurrentSide(id string) []SideRow {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.currentSideLocked(id)
}

// CurrentSideIDs is the scoped list as session ids (the window's arrow /
// [ ] walk).
func (s *Store) CurrentSideIDs(id string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, r := range s.currentSideLocked(id) {
		if !r.Header {
			out = append(out, r.Row.Id)
		}
	}
	return out
}

func (s *Store) currentSideLocked(id string) []SideRow {
	w := s.workspaceForSessionLocked(id)
	if w == nil {
		return s.sideLocked()
	}
	inAccount := false
	for _, sid := range w.SessionIds {
		if sid == id {
			inAccount = true
			break
		}
	}
	if !inAccount {
		return s.sideLocked()
	}
	title := w.Title
	if title == "" {
		title = w.Path
	}
	out := []SideRow{{Header: true, Title: title, Path: w.Path}}
	for _, sid := range w.SessionIds {
		if st := s.sessions[sid]; st != nil && !s.archived[sid] {
			out = append(out, SideRow{Row: s.rowLocked(st)})
		}
	}
	return out
}

func shortCwd(c string) string {
	if i := strings.LastIndex(c, "/"); i > 0 {
		c = c[i+1:]
	}
	return textutil.Truncate(c, 24, "…")
}

// Notify enqueues a toast/bell notice (non-blocking).
func (s *Store) Notify(n Notice) { s.pushNotice(n) }

// applyRequestContext records the request-context side state shared by
// the live event path and the history baseline (the transcript fold
// treats the event as transparent metadata, so LoadTail must absorb it
// explicitly). The event also carries the model the host will actually
// use for the next request; a different model voids the displayed effort.
func applyRequestContext(s *Store, st *Sess, d *protocol.RequestContextData) {
	st.Ctx = d
	s.noteModelWindow(d.Provider, d.Model, d.ContextWindow)
	if ms := st.ModelSel; ms != nil && d.Model != "" && d.Model != ms.Model {
		st.ModelSel = &protocol.ModelSelection{Provider: d.Provider, Model: d.Model}
	}
}

// applyModelSelectionState records the model a session runs, so the
// readout follows the selection instead of waiting for the next turn's
// request/context event. A selection that names no model (a host that
// echoed an empty one) keeps the last known model.
func applyModelSelectionState(st *Sess, sel *protocol.ModelSelection) {
	if sel == nil || sel.Model == "" {
		return
	}
	st.ModelSel = sel
	if st.Ctx == nil {
		st.Ctx = &protocol.RequestContextData{Provider: sel.Provider, Model: sel.Model}
		return
	}
	cp := *st.Ctx
	cp.Provider = sel.Provider
	cp.Model = sel.Model
	st.Ctx = &cp
}

// ApplyModelSelection records a model selection that was just applied to
// the session, so the UI shows the new model and effort immediately — the
// matching request/context event only arrives with the next turn.
func (s *Store) ApplyModelSelection(id string, sel *protocol.ModelSelection) {
	s.mu.Lock()
	defer s.mu.Unlock()
	applyModelSelectionState(s.Sess(id), sel)
	s.pushDirty()
}

// EnsureRow registers a session row if absent (no summary refresh).
func (s *Store) EnsureRow(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Sess(id)
}

// SetTitle updates the last known title (from session.rename).
func (s *Store) SetTitle(id, title string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.sessions[id]; st != nil {
		st.title = textutil.StripTerminal(title)
		s.pushDirty()
	}
}

// SetAgentPreset records the preset a session runs (after a successful
// agentPreset.select or a create response that names one).
func (s *Store) SetAgentPreset(id, preset string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.sessions[id]; st != nil {
		setSummary(st, func(s *protocol.SessionSummary) { s.AgentPreset = preset })
		s.pushDirty()
	}
}

// QueueFor returns the pending inbox items of one session.
func (s *Store) QueueFor(id string) []protocol.QueuedInboxItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.sessions[id]
	if st == nil {
		return nil
	}
	return append([]protocol.QueuedInboxItem(nil), st.Queue...)
}

// JobsFor returns the job snapshot of one session.
func (s *Store) JobsFor(id string) []protocol.JobView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.sessions[id]
	if st == nil {
		return nil
	}
	return append([]protocol.JobView(nil), st.Jobs...)
}

// ApprovalsFor returns pending approvals of one session.
func (s *Store) ApprovalsFor(id string) []*ApprovalPend {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.sessions[id]
	if st == nil {
		return nil
	}
	out := make([]*ApprovalPend, 0, len(st.approvals))
	for _, a := range st.approvals {
		out = append(out, a)
	}
	return out
}

// QuestionsFor returns pending question batches of one session.
func (s *Store) QuestionsFor(id string) []*QuestionPend {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.sessions[id]
	if st == nil {
		return nil
	}
	out := make([]*QuestionPend, 0, len(st.questions))
	for _, q := range st.questions {
		out = append(out, q)
	}
	return out
}

// ContextPressure is the host's "contextPressure" projection: the live
// context footprint (pressureTokens) against the advertised window
// (contextWindow). projectedTokens forecasts the in-flight turn.
type ContextPressure struct {
	PressureTokens  int `json:"pressureTokens"`
	ProjectedTokens int `json:"projectedTokens"`
	ContextWindow   int `json:"contextWindow"`
}

// decodeContextPressure parses one stored "contextPressure" projection
// value. nil when absent or when the host has no window to measure
// against (the bar then stays off instead of guessing).
func decodeContextPressure(v json.RawMessage) *ContextPressure {
	if len(v) == 0 {
		return nil
	}
	var p ContextPressure
	if err := json.Unmarshal(v, &p); err != nil || p.ContextWindow <= 0 {
		return nil
	}
	// Host-chosen ints feed the bar ratio (used*100): floor negatives and
	// cap absurd magnitudes so no arithmetic can overflow into a panic.
	const cap = 1 << 30
	if p.ProjectedTokens < 0 {
		p.ProjectedTokens = 0
	} else if p.ProjectedTokens > cap {
		p.ProjectedTokens = cap
	}
	if p.PressureTokens < 0 {
		p.PressureTokens = 0
	} else if p.PressureTokens > cap {
		p.PressureTokens = cap
	}
	if p.ContextWindow > cap {
		p.ContextWindow = cap
	}
	return &p
}

func decodeGoal(v json.RawMessage) *protocol.GoalProjected {
	if len(v) == 0 {
		return nil
	}
	var g protocol.GoalProjected
	if err := json.Unmarshal(v, &g); err != nil || g.Goal == nil {
		return nil
	}
	g.Goal.Objective = textutil.StripTerminal(g.Goal.Objective)
	return &g
}

// decodePermission parses one stored "permissions" projection value.
func decodePermission(v json.RawMessage) *protocol.PermissionProjection {
	if len(v) == 0 {
		return nil
	}
	var pp protocol.PermissionProjection
	if err := json.Unmarshal(v, &pp); err != nil {
		return nil
	}
	if len(pp.Options) == 0 && pp.CurrentValue == "" {
		return nil
	}
	pp.CurrentValue = textutil.StripTerminal(pp.CurrentValue)
	for i := range pp.Options {
		pp.Options[i].Value = textutil.StripTerminal(pp.Options[i].Value)
		pp.Options[i].Name = textutil.StripTerminal(pp.Options[i].Name)
		pp.Options[i].Description = textutil.StripTerminal(pp.Options[i].Description)
	}
	return &pp
}

// PermissionCatalog returns the cached preset table and whether a read
// has been attempted (an attempted read with no options means the
// deployment publishes no preset catalog).
func (s *Store) PermissionCatalog() ([]protocol.PermissionOption, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.permCatalog, s.permTried
}

// SetPermissionCatalog caches the deployment's preset table; tried=false
// clears the cache so the next cycle re-reads it (a re-baseline after a
// host reconnect may have joined a different deployment).
func (s *Store) SetPermissionCatalog(opts []protocol.PermissionOption, tried bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.permCatalog = opts
	s.permTried = tried
}

// StandardPresets is the canonical DSH sandbox-mode cycle order (dsh-base
// default preset table). It is the last-resort fallback: the deployment's
// own table comes from the permissionPresets catalog, and guessing a
// preset the deployment does not configure fails at the host command.
var StandardPresets = []string{"read-only", "workspace-write", "danger-full-access"}

// NextPermission returns the preset that follows cur in cycle order. The
// order is the deployment's preset table (catalog option order, else the
// projection's inline options); the derived "custom" entry is never a
// switch target, so a cycle starting from it (or from any value outside
// the list) lands on the first option. An empty table cycles
// StandardPresets.
func NextPermission(cur string, opts []protocol.PermissionOption) string {
	order := make([]string, 0, len(opts))
	for _, o := range opts {
		if o.Value != "" && o.Value != "custom" {
			order = append(order, o.Value)
		}
	}
	if len(order) == 0 {
		order = StandardPresets
	}
	for i, v := range order {
		if v == cur {
			return order[(i+1)%len(order)]
		}
	}
	return order[0]
}

func planModeOn(m map[string]any) bool {
	if b, ok := m["mode"].(string); ok {
		return b == "plan" || b == "on" || b == "enabled"
	}
	if b, ok := m["enabled"].(bool); ok {
		return b
	}
	if b, ok := m["active"].(bool); ok {
		return b
	}
	return false
}

func turnEndLevel(kind string) string {
	switch kind {
	case "completed", "forked":
		return "ok"
	case "interrupted", "aborted", "blocked":
		return "warn"
	default:
		return "err"
	}
}

func turnEndText(i *TurnEndInfo) string {
	dur := textutil.HumanDuration(time.Duration(i.Ms) * time.Millisecond)
	switch i.Kind {
	case "completed":
		return "turn done in " + dur
	case "interrupted", "aborted":
		return "turn interrupted after " + dur
	case "max-tokens":
		return "turn stopped at max tokens"
	case "forked":
		return "turn forked after " + dur
	default:
		t := "turn ended: " + i.Kind
		if i.Error != "" {
			t += " — " + i.Error
		}
		return t
	}
}
