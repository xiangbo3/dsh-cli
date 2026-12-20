// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

// The cookie-gated build's downlink: one /api/remote.mux WebSocket
// carrying every logical stream ($events, session/follow per open
// transcript, the global session/control, workspace/follow). The
// re-emit keeps the legacy DownlinkFrame vocabulary, so the app and the
// store do not see a second protocol.
package client

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"dsh-cli/internal/protocol"

	"github.com/coder/websocket"
)

// FollowAddr names one session/follow target: a session or one of its
// subagent transcripts.
type FollowAddr struct {
	Kind            string // "session" | "subagent"
	SessionId       string
	ParentSessionId string
	ChildSessionId  string
	Mode            string // subagent: one-shot | continuable
}

// FollowAddrKey is the dedupe key of a follow target.
func (a FollowAddr) Key() string {
	if a.Kind == "subagent" {
		return "subagent:" + a.ChildSessionId
	}
	return "session:" + a.SessionId
}

// Follow opens (or keeps) the follow stream of one transcript. Idempotent
// per address; it opens immediately when the mux epoch is live, and at
// epoch open otherwise. No-op on the legacy build (its mux follows every
// session by subscription).
func (s *Stream) Follow(a FollowAddr) {
	s.followMu.Lock()
	s.follows[a.Key()] = a
	live := s.mux
	s.followMu.Unlock()
	if live != nil {
		live.open(a)
	}
}

// Unfollow cancels one transcript's follow stream (and forgets it for
// later epochs).
func (s *Stream) Unfollow(a FollowAddr) {
	s.followMu.Lock()
	delete(s.follows, a.Key())
	live := s.mux
	s.followMu.Unlock()
	if live != nil {
		live.cancelAddr(a)
	}
}

// muxStream is one live /api/remote.mux epoch: the socket, the open
// streams, and the re-emit of their frames.
type muxStream struct {
	s    *Stream
	conn *websocket.Conn

	writeMu sync.Mutex
	idGen   uint32

	mu      sync.Mutex
	byID    map[string]*muxSub // streamId → subscription
	byAddr  map[string]string  // follow key → streamId (follows only)
	follows []FollowAddr

	// attempts binds a live model attempt (assistant-stream frames) to
	// its (turn, step) so chunk frames can be re-emitted as legacy
	// assistant/chunk events. Guarded by mu. The timestamp lets the
	// overflow sweep retire only the long-dead entries (a whole-map
	// clear would orphan an in-flight attempt's later chunks).
	attempts map[string]attemptRef
}

// attemptRef is one live model attempt's binding.
type attemptRef struct {
	turn int
	step int
	at   int64 // local unix ms at start
}

type muxSub struct {
	endpoint string // $events | session/follow | session/control | workspace/follow
	addr     FollowAddr
}

// muxLoop drives the reconnect ladder of the new dialect: dial with the
// session cookie (exchanging first when a token is held and the cookie
// is missing or was just rejected by the gate), open the fixed streams
// plus every active follow, and hold until death.
// On death the whole epoch is torn down and re-dialed: the streams
// re-baseline (snapshots, control and workspace baselines), which the
// status pulse tells the app to re-baseline against.
func (s *Stream) muxLoop(ctx context.Context) {
	var backoff time.Duration
	lastDialFailed := false
	for {
		// Drop approval sides whose other half died with a previous
		// epoch (and any that aged past 2 minutes): run this on every
		// (re)connect — a long-lived epoch must not accumulate parked
		// one-sided entries forever, and a replayed asked side must not
		// join with a dead epoch's answerable eventId.
		s.conn.StaleApprovals(time.Now().Add(-2 * time.Minute))
		if s.conn.Token() != "" && (s.conn.Cookie() == "" || lastDialFailed) {
			// The WS gate rejects a missing or untrusted cookie before
			// any HTTP retry path could re-exchange it: exchange up
			// front when a token is held and no cookie is, or after a
			// failed dial (a held cookie the host no longer accepts -
			// expired, or the host secret rotated - needs a fresh
			// mint). The exchange is self-throttled, so the retry
			// ladder costs at most one mint per window; a failed one
			// (host down) just costs the dial the same backoff.
			dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_ = s.conn.Exchange(dctx, s.conn.ProbeClient())
			cancel()
		}
		dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, _, err := websocket.Dial(dctx, s.muxURL(), s.wsOpts())
		cancel()
		if err != nil {
			lastDialFailed = true
			select {
			case <-ctx.Done():
				return
			default:
			}
			backoff = nextBackoff(backoff)
			s.emitStatus(false)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			continue
		}
		lastDialFailed = false
		backoff = 0
		conn.SetReadLimit(4 << 20)
		m := &muxStream{
			s:        s,
			conn:     conn,
			byID:     map[string]*muxSub{},
			byAddr:   map[string]string{},
			attempts: map[string]attemptRef{},
		}
		s.followMu.Lock()
		s.mux = m
		s.followMu.Unlock()

		// Fixed stream set: the event bus, the global control surface,
		// and the workspace registry. Follows ride per transcript.
		m.openFixed()
		s.followMu.Lock()
		m.follows = make([]FollowAddr, 0, len(s.follows))
		for _, a := range s.follows {
			m.follows = append(m.follows, a)
		}
		s.followMu.Unlock()
		for _, a := range m.follows {
			m.open(a)
		}

		dead := make(chan struct{})
		var once sync.Once
		die := func() { once.Do(func() { close(dead) }) }
		go m.reader(ctx, die)
		pingStop := make(chan struct{})
		var pingWG sync.WaitGroup
		pingWG.Add(1)
		go func() {
			defer pingWG.Done()
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-pingStop:
					return
				case <-t.C:
					if err := conn.Ping(ctx); err != nil {
						die()
						return
					}
				}
			}
		}()
		s.emitStatus(true)

		select {
		case <-ctx.Done():
		case <-dead:
			s.emitStatus(false)
		}
		close(pingStop)
		pingWG.Wait()
		conn.Close(websocket.StatusNormalClosure, "")
		// Per-epoch teardown (inline, not a loop-scoped defer: a defer
		// here would pin every dead epoch until the process ends):
		// forget the installed mux and end the answer token of the
		// generation that just died.
		s.followMu.Lock()
		if s.mux == m {
			s.mux = nil
		}
		s.followMu.Unlock()
		s.conn.ClearClientID()
	}
}

// muxURL is the new build's single downlink address.
func (s *Stream) muxURL() string {
	return strings.TrimRight(s.wsBase, "/") + protocol.StreamRemoteMux
}

func (s *Stream) wsOpts() *websocket.DialOptions {
	// The gate wants the session cookie; the Origin fence wants a
	// truthful origin (the scheme the socket rides on).
	hdr := http.Header{"Origin": []string{s.origin}}
	if ck := s.conn.Cookie(); ck != "" {
		hdr.Set("Cookie", ck)
	}
	return &websocket.DialOptions{HTTPHeader: hdr}
}

// reader pumps the socket until it dies, routing every frame to its
// stream's re-emit.
func (m *muxStream) reader(ctx context.Context, die func()) {
	defer die()
	for {
		readCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		_, data, err := m.conn.Read(readCtx)
		cancel()
		if err != nil {
			return
		}
		m.route(data)
		select {
		case <-ctx.Done():
			return
		default:
		}
	}
}

// openFixed opens the always-on streams of an epoch.
func (m *muxStream) openFixed() {
	m.openStream("$events", FollowAddr{})
	m.openStream("session/control", FollowAddr{})
	m.openStream("workspace/follow", FollowAddr{})
}

// open opens (or re-opens) one transcript follow.
func (m *muxStream) open(a FollowAddr) {
	m.mu.Lock()
	if _, dup := m.byAddr[a.Key()]; dup {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	m.openStream("session/follow", a)
}

// cancelAddr cancels one transcript follow.
func (m *muxStream) cancelAddr(a FollowAddr) {
	m.mu.Lock()
	id, ok := m.byAddr[a.Key()]
	if ok {
		delete(m.byAddr, a.Key())
		if sub, ok2 := m.byID[id]; ok2 {
			delete(m.byID, id)
			sub.endpoint = ""
		}
	}
	m.mu.Unlock()
	if ok {
		m.send(muxMsg{Type: "cancel", StreamId: id})
	}
}

// openStream allocates a stream id, registers the subscription, and sends
// the open message.
func (m *muxStream) openStream(endpoint string, a FollowAddr) {
	id := "c" + strconv.FormatUint(uint64(m.nextID()), 10)
	m.mu.Lock()
	m.byID[id] = &muxSub{endpoint: endpoint, addr: a}
	if endpoint == "session/follow" {
		m.byAddr[a.Key()] = id
	}
	m.mu.Unlock()

	m.send(muxMsg{Type: "open", StreamId: id, Endpoint: endpoint, Payload: mustJSON(followOpenPayload(endpoint, a))})
}

// muxMsg is one uplink control message. The shapes are fixed: the maps
// they used to cost a key string and an allocation per send.
type muxMsg struct {
	Type     string          `json:"type"`
	StreamId string          `json:"streamId"`
	Endpoint string          `json:"endpoint,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

// followOpenPayload builds the open payload of one stream. A session
// follow opts into assistantStream: the host only forwards its live model
// frames when asked, and without those chunks no decode window is ever
// observed, so the t/s readout has nothing to rate.
func followOpenPayload(endpoint string, a FollowAddr) followOpenArgs {
	if endpoint != "session/follow" {
		return followOpenArgs{}
	}
	var address followAddress
	if a.Kind == "subagent" {
		address = followAddress{Kind: "subagent", ParentSessionId: a.ParentSessionId, ChildSessionId: a.ChildSessionId, Mode: a.Mode}
	} else {
		address = followAddress{Kind: "session", SessionId: a.SessionId}
	}
	return followOpenArgs{Args: followOpenRequest{Request: &followOpenReqBody{Address: address, AssistantStream: true}}}
}

// followOpenArgs is the open payload envelope (an empty args object when
// the stream takes no request): both fields are pointers/bools with
// omitempty, so a stream without a request marshals exactly {"args":{}}.
type followOpenArgs struct {
	Args followOpenRequest `json:"args"`
}

type followOpenRequest struct {
	Request *followOpenReqBody `json:"request,omitempty"`
}

// followOpenReqBody is the SessionFollowRequest: the host's strict args
// descriptor carries address, activate and assistantStream as its
// fields — assistantStream beside the request (not inside it) rejects
// the open outright and the follow stream dies with zero frames.
type followOpenReqBody struct {
	Address         followAddress `json:"address"`
	AssistantStream bool          `json:"assistantStream,omitempty"`
}

// followAddress names the follow target (session or subagent).
type followAddress struct {
	Kind            string `json:"kind"`
	SessionId       string `json:"sessionId,omitempty"`
	ParentSessionId string `json:"parentSessionId,omitempty"`
	ChildSessionId  string `json:"childSessionId,omitempty"`
	Mode            string `json:"mode,omitempty"`
}

func (m *muxStream) nextID() uint32 {
	m.mu.Lock()
	m.idGen++
	id := m.idGen
	m.mu.Unlock()
	return id
}

// send writes one multiplex message.
func (m *muxStream) send(v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.conn.Write(wctx, websocket.MessageText, raw); err != nil {
		// A dead write side the read loop has not noticed would stall
		// every control frame (subscribes, follow opens): drop the socket
		// now and let the reconnect ladder re-baseline immediately.
		go m.conn.Close(websocket.StatusGoingAway, "write failed")
	}
}

// route dispatches one socket frame to its stream's re-emit.
func (m *muxStream) route(data []byte) {
	var msg struct {
		Type     string          `json:"type"`
		StreamId string          `json:"streamId"`
		Value    json.RawMessage `json:"value"`
		Error    json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return
	}
	sub, endpoint := m.subFor(msg.StreamId)
	switch msg.Type {
	case "item":
		if sub == nil || len(msg.Value) == 0 {
			return
		}
		m.emit(sub, endpoint, msg.Value)
	case "end":
		// A stream ended (the host closed it): drop the registration.
		// The epoch's teardown + re-open re-baselines on reconnect.
		if sub == nil {
			return
		}
		m.mu.Lock()
		if sub.addr.Key() != "" && sub.endpoint == "session/follow" {
			delete(m.byAddr, sub.addr.Key())
		}
		delete(m.byID, msg.StreamId)
		sub.endpoint = ""
		m.mu.Unlock()
	case "error":
		var e struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		code, message := "", ""
		if json.Unmarshal(msg.Error, &e) == nil {
			code, message = e.Code, e.Message
		}
		m.emitFrame(DownlinkFrame{
			Kind:    protocol.FStreamError,
			Payload: mustJSON(protocol.StreamError{Type: protocol.FStreamError, Error: protocol.RpcError{Code: code, Message: message}}),
		})
	}
}

func (m *muxStream) subFor(id string) (*muxSub, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sub := m.byID[id]
	if sub == nil {
		return nil, ""
	}
	// Snapshot the endpoint under the lock: cancelAddr and route("end")
	// clear it from other goroutines, and emit dereferences it unlocked.
	return sub, sub.endpoint
}

// emit re-emits one stream item as legacy downlink frames.
func (m *muxStream) emit(sub *muxSub, endpoint string, value json.RawMessage) {
	switch endpoint {
	case "$events":
		m.emitEvents(value)
	case "session/follow":
		m.emitFollow(sub.addr, value)
	case "session/control":
		m.emitControl(value)
	case "workspace/follow":
		m.emitWorkspaces(value)
	}
}

// emitEvents re-emits the $events stream (ready, emits, waterfalls).
func (m *muxStream) emitEvents(value json.RawMessage) {
	var v struct {
		Type     string `json:"type"`
		ClientId string `json:"clientId"`
		Host     *struct {
			Home string `json:"home"`
		} `json:"host"`
		Event   string            `json:"event"`
		Args    []json.RawMessage `json:"args"`
		EventId string            `json:"eventId"`
		AgentId string            `json:"agentId"`
		Request json.RawMessage   `json:"request"`
	}
	if err := json.Unmarshal(value, &v); err != nil {
		return
	}
	switch v.Type {
	case "ready":
		home := ""
		if v.Host != nil {
			home = v.Host.Home
		}
		// Only the installed epoch may set the facts: an unjoined
		// reader of a dead epoch must not overwrite (or resurrect)
		// the live generation's answer token.
		m.s.followMu.Lock()
		live := m.s.mux == m
		m.s.followMu.Unlock()
		if live {
			m.s.conn.SetHostFacts(v.ClientId, home)
		}
	case "emit":
		m.reEmit(v.Event, v.Args)
	case "waterfall":
		m.reWaterfall(v.Event, v.EventId, v.AgentId, v.Request)
	}
}

// reEmit maps a forwarded bus emit onto the legacy host-frame vocabulary
// (the new host pushes the session registry and preset changes on the
// bus instead of the old host stream).
func (m *muxStream) reEmit(event string, args []json.RawMessage) {
	one := func(i int) (string, bool) {
		if i >= len(args) {
			return "", false
		}
		var s string
		if json.Unmarshal(args[i], &s) != nil {
			return "", false
		}
		return s, true
	}
	host := func(f protocol.HostFrame) {
		m.emitFrame(DownlinkFrame{Kind: f.Type, Payload: mustJSON(f)})
	}
	switch event {
	case "api-session/added":
		if len(args) < 1 {
			return
		}
		var sum protocol.SessionSummary
		if json.Unmarshal(args[0], &sum) != nil {
			return
		}
		host(protocol.HostFrame{
			Type:            protocol.FHostSessionAdded,
			SessionId:       sum.SessionId,
			Blank:           sum.Blank,
			ParentSessionId: sum.ParentSessionId,
			Origin:          sum.Origin,
			Cwd:             sum.Cwd,
			AgentPreset:     sum.AgentPreset,
		})
	case "api-session/removed":
		if sid, ok := one(0); ok {
			host(protocol.HostFrame{Type: protocol.FHostSessionRemoved, SessionId: sid})
		}
	case "api-session/status":
		if sid, ok := one(0); ok {
			var running bool
			if len(args) > 1 {
				_ = json.Unmarshal(args[1], &running)
			}
			host(protocol.HostFrame{Type: protocol.FHostSessionStatus, SessionId: sid, Running: running})
		}
	case "api-session/error":
		if sid, ok := one(0); ok {
			msg, _ := one(1)
			host(protocol.HostFrame{Type: protocol.FHostAgentError, SessionId: sid, Message: msg})
		}
	case "api-session/activity":
		if sid, ok := one(0); ok {
			var ts int64
			if len(args) > 1 {
				_ = json.Unmarshal(args[1], &ts)
			}
			m.emitFrame(DownlinkFrame{
				Kind: protocol.FMuxActivity,
				Payload: mustJSON(struct {
					Type      string `json:"type"`
					SessionId string `json:"sessionId"`
					UpdatedAt int64  `json:"updatedAt"`
				}{protocol.FMuxActivity, sid, ts}),
			})
		}
	case "agent-preset/selected":
		if sid, ok := one(0); ok {
			if p, ok2 := one(1); ok2 {
				m.emitFrame(DownlinkFrame{
					Kind: protocol.FMuxPresetSelected,
					Payload: mustJSON(struct {
						Type        string `json:"type"`
						SessionId   string `json:"sessionId"`
						AgentPreset string `json:"agentPreset"`
					}{protocol.FMuxPresetSelected, sid, p}),
				})
			}
		}
	case "settings/document-updated":
		// Model parameters (context windows, catalogs) live in these
		// documents: forward so the context bar's cached windows re-pull.
		m.emitFrame(DownlinkFrame{Kind: protocol.FMuxSettingsChanged, Payload: mustJSON(struct{}{})})
	}
	// The rest (commands/change, the credentials and llm notices,
	// cordis/*) need no store reaction: the legacy build did not push
	// them either.
}

// reWaterfall maps a forwarded waterfall event onto the legacy
// answerable-frame vocabulary. The approval id join lives on the conn:
// the session log side (approval/asked) and this side (the answerable
// eventId) arrive independently.
func (m *muxStream) reWaterfall(event, eventId, agentId string, request json.RawMessage) {
	switch event {
	case "approval/request":
		var req struct {
			ToolName string `json:"toolName"`
			CallId   string `json:"callId"`
			Reason   string `json:"reason"`
		}
		if json.Unmarshal(request, &req) != nil {
			return
		}
		approvalId, complete := m.s.conn.ApprovalWaterfall(agentId, eventId, req.ToolName, req.CallId, req.Reason)
		if !complete {
			return // the asked side has not landed yet (or will not)
		}
		m.emitApproval(agentId, eventId, approvalId, req.ToolName, req.CallId, req.Reason)
	case "user-questions/request":
		var req struct {
			Questions []protocol.QuestionItem `json:"questions"`
		}
		if json.Unmarshal(request, &req) != nil {
			return
		}
		m.emitFrame(DownlinkFrame{
			RpcId: eventId,
			Kind:  protocol.FMuxQuestionReq,
			Payload: mustJSON(protocol.MuxQuestionRequested{
				Type:      protocol.FMuxQuestionReq,
				SessionId: agentId,
				Questions: req.Questions,
			}),
		})
	}
}

// emitApproval emits the answerable approval frame once both id sides
// are joined.
func (m *muxStream) emitApproval(sessionId, requestId, approvalId, toolName, callId, reason string) {
	m.emitFrame(DownlinkFrame{
		RpcId: requestId,
		Kind:  protocol.FMuxApprovalReq,
		Payload: mustJSON(protocol.MuxApprovalRequested{
			Type:       protocol.FMuxApprovalReq,
			SessionId:  sessionId,
			ApprovalId: approvalId,
			ToolName:   toolName,
			CallId:     callId,
			Reason:     reason,
		}),
	})
}

// emitFollow re-emits one transcript follow stream: the snapshot
// (watermark + projection baseline) and the live events, plus the
// approval join from the session-log side.
func (m *muxStream) emitFollow(addr FollowAddr, value json.RawMessage) {
	var v struct {
		Type   string `json:"type"`
		Header *struct {
			Id string `json:"id"`
		} `json:"header"`
		Cursor  int64 `json:"cursor"`
		Records []struct {
			Type  string                `json:"type"`
			Event protocol.SessionEvent `json:"event"`
		} `json:"records"`
		Projections *struct {
			AsOfSeq int64                      `json:"asOfSeq"`
			Values  map[string]json.RawMessage `json:"values"`
		} `json:"projections"`
		AssistantStream *struct {
			ActiveAttempt *struct {
				AttemptId string            `json:"attemptId"`
				Turn      int               `json:"turn"`
				Step      int               `json:"step"`
				Stream    []json.RawMessage `json:"stream"`
			} `json:"activeAttempt"`
		} `json:"assistantStream"`
		Event protocol.SessionEvent `json:"event"`
	}
	if err := json.Unmarshal(value, &v); err != nil {
		return
	}
	sid := addr.SessionId
	if v.Header != nil && v.Header.Id != "" {
		sid = v.Header.Id
	}
	switch v.Type {
	case "snapshot":
		// The page endpoint verifies its throughSeq against the log
		// tail: record the cursor so the unary side can page it.
		m.s.conn.SetCursor(sid, v.Cursor)
		m.emitFrame(DownlinkFrame{
			Kind: protocol.FMuxSubscribed,
			Payload: mustJSON(struct {
				Type      string `json:"type"`
				SessionId string `json:"sessionId"`
				LastSeq   int64  `json:"lastSeq"`
			}{protocol.FMuxSubscribed, sid, v.Cursor}),
		})
		if v.Projections != nil {
			// The tail page of the new build carries no projection
			// baseline: this is the only one the store gets, so it
			// lands here as legacy projection frames (seq = the
			// baseline watermark, which the per-key guard accepts only
			// when no newer live value is held).
			for key, val := range v.Projections.Values {
				m.emitProjection(sid, key, v.Projections.AsOfSeq, val)
			}
		}
		if v.AssistantStream != nil && v.AssistantStream.ActiveAttempt != nil {
			// A model call was in flight when the follow opened: replay
			// its recorded chunks so the transcript shows the partial
			// answer (the live frames continue from the next index).
			// The baseline carries the compact record form, expanded
			// here the way the host expands it for history replay.
			at := v.AssistantStream.ActiveAttempt
			m.mu.Lock()
			m.attempts[at.AttemptId] = attemptRef{at.Turn, at.Step, time.Now().UnixMilli()}
			m.mu.Unlock()
			for _, tc := range expandStreamRecords(at.Stream) {
				m.emitChunkEvent(sid, at.Turn, at.Step, tc.time, tc.chunk)
			}
		}
	case "event":
		m.handleFollowEvent(sid, v.Event)
	case "assistant-stream":
		m.emitAssistantStream(sid, value)
	}
}

// emitAssistantStream re-emits the live model stream as the legacy
// assistant/chunk events the fold already understands: a start frame
// binds the attempt to its (turn, step), a chunk frame carries one
// StreamChunk, and an end frame closes the attempt — an abandoned one
// (retry, stream error) also drops the partial row the chunks built,
// while a committed one is superseded by the assistant/message event.
func (m *muxStream) emitAssistantStream(sid string, value json.RawMessage) {
	var v struct {
		Frame struct {
			Type      string          `json:"type"`
			AttemptId string          `json:"attemptId"`
			Turn      int             `json:"turn"`
			Step      int             `json:"step"`
			Time      int64           `json:"time"`
			Chunk     json.RawMessage `json:"chunk"`
			Outcome   *struct {
				Kind string `json:"kind"`
			} `json:"outcome"`
		} `json:"frame"`
	}
	if json.Unmarshal(value, &v) != nil {
		return
	}
	f := v.Frame
	switch f.Type {
	case "start":
		m.mu.Lock()
		if len(m.attempts) > 128 {
			// A lost end frame must not leak the map: retire the
			// long-dead entries first, hard-reset only if the sweep
			// leaves the map full.
			now := time.Now().UnixMilli()
			for id, ref := range m.attempts {
				if now-ref.at > 5*60*1000 {
					delete(m.attempts, id)
				}
			}
			if len(m.attempts) > 128 {
				m.attempts = map[string]attemptRef{}
			}
		}
		m.attempts[f.AttemptId] = attemptRef{f.Turn, f.Step, time.Now().UnixMilli()}
		m.mu.Unlock()
	case "chunk":
		m.mu.Lock()
		ref, ok := m.attempts[f.AttemptId]
		m.mu.Unlock()
		if !ok {
			return
		}
		var c protocol.StreamChunk
		if len(f.Chunk) == 0 || json.Unmarshal(f.Chunk, &c) != nil {
			return
		}
		m.emitChunkEvent(sid, ref.turn, ref.step, f.Time, &c)
	case "end":
		m.mu.Lock()
		delete(m.attempts, f.AttemptId)
		m.mu.Unlock()
		if f.Outcome != nil && f.Outcome.Kind == "abandoned" {
			m.emitFrame(DownlinkFrame{
				Kind: protocol.FMuxEvent,
				Sess: sid,
				Event: &protocol.SessionEvent{Type: "assistant/stream-end", Time: time.Now().UnixMilli(),
					Data: mustJSON(protocol.StreamEndData{Outcome: "abandoned"})},
			})
		}
	}
}

// emitChunkEvent re-emits one StreamChunk as a synthetic assistant/chunk
// event (seq 0: the fold accepts synthetic events below the watermark).
// The frame carries the decoded delta: the pump pays no JSON on the hot
// path.
func (m *muxStream) emitChunkEvent(sid string, turn, step int, when int64, c *protocol.StreamChunk) {
	if when == 0 {
		when = time.Now().UnixMilli()
	}
	m.emitFrame(DownlinkFrame{
		Kind:  protocol.FMuxEvent,
		Event: &protocol.SessionEvent{Type: "assistant/chunk", Time: when},
		Sess:  sid,
		Chunk: c,
		Turn:  turn,
		Step:  step,
	})
}

type timedChunk struct {
	time  int64
	chunk *protocol.StreamChunk
}

// expandStreamRecords expands the compact AssistantStreamRecord form
// (text-chunks / reasoning-chunks / tool-call-chunks / chunk) into the
// exact timed StreamChunk sequence, mirroring the host's
// expandAssistantStream so a reconnecting follow replays the same
// partial the live stream painted.
func expandStreamRecords(records []json.RawMessage) []timedChunk {
	var out []timedChunk
	for _, rec := range records {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(rec, &head) != nil {
			continue
		}
		switch head.Type {
		case "chunk":
			var v struct {
				Time  int64                 `json:"time"`
				Chunk *protocol.StreamChunk `json:"chunk"`
			}
			if json.Unmarshal(rec, &v) == nil && v.Chunk != nil {
				out = append(out, timedChunk{v.Time, v.Chunk})
			}
		case "text-chunks", "reasoning-chunks", "tool-call-chunks":
			var v struct {
				Index int      `json:"index"`
				Time0 int64    `json:"time0"`
				Dt    []int64  `json:"dt"`
				Texts []string `json:"texts"`
				Args  []string `json:"args"`
				Id    string   `json:"id"`
				Name  *string  `json:"name"`
			}
			if json.Unmarshal(rec, &v) != nil {
				continue
			}
			ctype := "text-delta"
			members := v.Texts
			switch head.Type {
			case "reasoning-chunks":
				ctype = "reasoning-delta"
			case "tool-call-chunks":
				ctype, members = "tool-call-delta", v.Args
			}
			t := v.Time0
			for i, mem := range members {
				if i > 0 && i-1 < len(v.Dt) {
					t += v.Dt[i-1]
				}
				var c protocol.StreamChunk
				switch ctype {
				case "text-delta", "reasoning-delta":
					c = protocol.StreamChunk{Type: ctype, Index: v.Index, Text: mem}
				default:
					c = protocol.StreamChunk{Type: ctype, Index: v.Index, Id: v.Id, ArgumentsDelta: mem}
					if v.Name != nil {
						c.Name = *v.Name
					}
				}
				out = append(out, timedChunk{t, &c})
			}
		}
	}
	return out
}

// handleFollowEvent re-emits one session-log event and runs the
// approval join (the asked/decided data carries the approval id; the
// answerable eventId rides the $events waterfall side).
func (m *muxStream) handleFollowEvent(sid string, ev protocol.SessionEvent) {
	switch ev.Type {
	case "approval/asked":
		var d struct {
			Id       string `json:"id"`
			ToolName string `json:"toolName"`
			CallId   string `json:"callId"`
			Reason   string `json:"reason"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.Id != "" {
			requestId, complete := m.s.conn.ApprovalAsked(sid, d.Id, d.ToolName, d.CallId, d.Reason)
			if complete {
				m.emitApproval(sid, requestId, d.Id, d.ToolName, d.CallId, d.Reason)
			}
		}
	case "approval/decided":
		var d struct {
			Id      string `json:"id"`
			Outcome string `json:"outcome"`
		}
		if json.Unmarshal(ev.Data, &d) == nil && d.Id != "" {
			m.emitFrame(DownlinkFrame{
				Kind: protocol.FMuxApprovalRes,
				Payload: mustJSON(protocol.MuxApprovalResolved{
					Type:       protocol.FMuxApprovalRes,
					SessionId:  sid,
					ApprovalId: d.Id,
					Outcome:    d.Outcome,
				}),
			})
		}
	}
	// Every log event (including the approval ones: the transcript
	// renders them) rides the legacy session/event frame. The event is
	// already decoded: carry it, skip the envelope re-pack.
	cp := ev
	m.emitFrame(DownlinkFrame{Kind: protocol.FMuxEvent, Sess: sid, Event: &cp})
}

// emitProjection emits one legacy projection frame.
func (m *muxStream) emitProjection(sessionId, key string, seq int64, value json.RawMessage) {
	m.emitFrame(DownlinkFrame{
		Kind: protocol.FMuxProjection,
		Payload: mustJSON(protocol.MuxProjection{
			Type:      protocol.FMuxProjection,
			SessionId: sessionId,
			Key:       key,
			Value:     value,
			Seq:       seq,
		}),
	})
}

// emitControl re-emits the global control stream (the pending-inbox,
// job, and projection surfaces of every session).
func (m *muxStream) emitControl(value json.RawMessage) {
	var v struct {
		Type      string          `json:"type"`
		Value     json.RawMessage `json:"value"` // baseline block
		SessionId string          `json:"sessionId"`
		Items     json.RawMessage `json:"items"`
		Jobs      json.RawMessage `json:"jobs"`
	}
	if err := json.Unmarshal(value, &v); err != nil {
		return
	}
	switch v.Type {
	case "baseline":
		var bl struct {
			Queues      map[string]json.RawMessage `json:"queues"`
			Jobs        map[string]json.RawMessage `json:"jobs"`
			Projections map[string]json.RawMessage `json:"projections"`
		}
		if json.Unmarshal(v.Value, &bl) != nil {
			return
		}
		for sid, raw := range bl.Queues {
			m.emitQueued(sid, raw)
		}
		for sid, raw := range bl.Jobs {
			m.emitJobs(sid, raw)
		}
		for sid, raw := range bl.Projections {
			var pb struct {
				AsOfSeq int64                      `json:"asOfSeq"`
				Values  map[string]json.RawMessage `json:"values"`
			}
			if json.Unmarshal(raw, &pb) != nil {
				continue
			}
			for key, val := range pb.Values {
				m.emitProjection(sid, key, pb.AsOfSeq, val)
			}
		}
	case "queue":
		m.emitQueued(v.SessionId, v.Items)
	case "jobs":
		m.emitJobs(v.SessionId, v.Jobs)
	case "projection":
		// The live change frame carries every projection key one
		// committed event moved (each change's value under `val`, the
		// frame's seq shared across them); emit one legacy frame per
		// key so the store's per-key guard folds each independently.
		var fr struct {
			SessionId string `json:"sessionId"`
			Seq       int64  `json:"seq"`
			Changes   []struct {
				Key string          `json:"key"`
				Val json.RawMessage `json:"val"`
			} `json:"changes"`
		}
		if json.Unmarshal(value, &fr) != nil {
			return
		}
		for _, ch := range fr.Changes {
			m.emitProjection(fr.SessionId, ch.Key, fr.Seq, ch.Val)
		}
	}
}

// emitQueued maps a new queue snapshot onto the legacy inbox shape.
func (m *muxStream) emitQueued(sessionId string, raw json.RawMessage) {
	var items []struct {
		Id        string `json:"id"`
		Placement string `json:"placement"`
		RpcId     string `json:"rpcId"`
		Message   *struct {
			Id      string          `json:"id"`
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return
	}
	out := make([]protocol.QueuedInboxItem, 0, len(items))
	for _, it := range items {
		q := protocol.QueuedInboxItem{Id: it.Id, Placement: it.Placement}
		if it.Message != nil {
			q.Message = protocol.Message{Id: it.Message.Id, Role: "user"}
			if len(it.Message.Content) > 0 {
				_ = json.Unmarshal(it.Message.Content, &q.Message.Content)
			}
		}
		out = append(out, q)
	}
	m.emitFrame(DownlinkFrame{
		Kind:    protocol.FMuxQueue,
		Payload: mustJSON(protocol.MuxQueue{Type: protocol.FMuxQueue, SessionId: sessionId, Items: out}),
	})
}

// emitJobs re-emits one session's job snapshot (same shape across
// builds).
func (m *muxStream) emitJobs(sessionId string, raw json.RawMessage) {
	var jobs []protocol.JobView
	if json.Unmarshal(raw, &jobs) != nil {
		return
	}
	m.emitFrame(DownlinkFrame{
		Kind:    protocol.FMuxJobs,
		Payload: mustJSON(protocol.MuxJobs{Type: protocol.FMuxJobs, SessionId: sessionId, Jobs: jobs}),
	})
}

// emitWorkspaces folds the workspace/follow stream into the registry
// mirror and re-emits the legacy host frames.
func (m *muxStream) emitWorkspaces(value json.RawMessage) {
	var v struct {
		Type  string `json:"type"`
		Value *struct {
			Items              []protocol.WorkspaceView `json:"items"`
			ArchivedSessionIds []string                 `json:"archivedSessionIds"`
		} `json:"value"`
		Workspace    *protocol.WorkspaceView `json:"workspace"`
		WorkspaceId  string                  `json:"workspaceId"`
		WorkspaceIds []string                `json:"workspaceIds"`
		Archived     []string                `json:"archivedSessionIds"`
	}
	if err := json.Unmarshal(value, &v); err != nil {
		return
	}
	host := func(f protocol.HostFrame) {
		m.emitFrame(DownlinkFrame{Kind: f.Type, Payload: mustJSON(f)})
	}
	switch v.Type {
	case "baseline":
		if v.Value == nil {
			return
		}
		m.s.conn.SetWorkspaceBaseline(v.Value.Items, v.Value.ArchivedSessionIds)
		for i := range v.Value.Items {
			w := v.Value.Items[i]
			raw := mustJSON(w)
			host(protocol.HostFrame{Type: protocol.FHostWorkspaceChanged, Workspace: raw})
		}
		if v.Value.ArchivedSessionIds != nil {
			host(protocol.HostFrame{Type: protocol.FHostArchived, ArchivedSessionIds: v.Value.ArchivedSessionIds})
		}
	case "upsert":
		if v.Workspace == nil {
			return
		}
		raw := mustJSON(*v.Workspace)
		m.s.conn.WorkspaceApply("upsert", v.Workspace, "", nil, nil)
		host(protocol.HostFrame{Type: protocol.FHostWorkspaceChanged, Workspace: raw})
	case "remove":
		m.s.conn.WorkspaceApply("remove", nil, v.WorkspaceId, nil, nil)
		host(protocol.HostFrame{Type: protocol.FHostWorkspaceRemoved, WorkspaceId: v.WorkspaceId})
	case "order":
		m.s.conn.WorkspaceApply("order", nil, "", v.WorkspaceIds, nil)
		host(protocol.HostFrame{Type: protocol.FHostOrderChanged, WorkspaceIds: v.WorkspaceIds})
	case "archived":
		m.s.conn.WorkspaceApply("archived", nil, "", nil, v.Archived)
		host(protocol.HostFrame{Type: protocol.FHostArchived, ArchivedSessionIds: v.Archived})
	}
}

// emitFrame is the shared frame queue with the slow-consumer drop watch.
func (m *muxStream) emitFrame(f DownlinkFrame) {
	if f.Raw == nil {
		f.Raw = f.Payload
	}
	select {
	case m.s.frames <- f:
		m.s.consec.Store(0)
	default:
		// Slow consumer: give it 2s before dropping (the drop-watch
		// re-baselines). The fast path no longer pays a time.After
		// timer per frame — only a genuinely blocked send does.
		t := time.NewTimer(2 * time.Second)
		select {
		case m.s.frames <- f:
			t.Stop()
			m.s.consec.Store(0)
		case <-t.C:
			m.s.dropped.Add(1)
			if m.s.consec.Add(1) >= dropWatch {
				m.s.consec.Store(0)
				select {
				case m.s.drops <- struct{}{}:
				default:
				}
			}
		}
	}
}

// dialect resolves the build generation for the stream: a probe before
// the first dial (the transport errors keep the backoff ladder going).
func (s *Stream) dialect(ctx context.Context) (Dialect, error) {
	if d := s.conn.Dialect(); d != 0 {
		return d, nil
	}
	return s.conn.Detect(ctx, s.conn.ProbeClient())
}
