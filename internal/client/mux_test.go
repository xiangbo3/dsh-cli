// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package client

import (
	"encoding/json"
	"testing"
	"time"

	"dsh-cli/internal/protocol"
)

// newMuxTest builds a Stream + muxStream pair that bypasses the socket so
// the re-emit (new wire → legacy DownlinkFrame) can be driven directly.
func newMuxTest(t *testing.T) (*Stream, *muxStream) {
	t.Helper()
	s := NewStream("http://127.0.0.1:0")
	m := &muxStream{s: s, byID: map[string]*muxSub{}, byAddr: map[string]string{}, attempts: map[string]attemptRef{}}
	// Production installs the epoch's mux before its reader runs (the
	// ready frame only lands on the live epoch); mirror that invariant.
	s.followMu.Lock()
	s.mux = m
	s.followMu.Unlock()
	return s, m
}

// drainFrames returns the frames emitted so far (bounded by a short wait).
func drainFrames(t *testing.T, s *Stream) []DownlinkFrame {
	t.Helper()
	var out []DownlinkFrame
	for {
		select {
		case f := <-s.frames:
			out = append(out, f)
		case <-time.After(20 * time.Millisecond):
			return out
		}
	}
}

func findFrame(frames []DownlinkFrame, kind string) *DownlinkFrame {
	for i := range frames {
		if frames[i].Kind == kind {
			return &frames[i]
		}
	}
	return nil
}

// TestFollowOpenPayload pins the session/follow open request: the address
// is carried and assistantStream is opted into (the host only forwards live
// model frames on that flag, and without them the t/s readout never sees a
// decode window). Non-follow streams get an empty args map.
func TestFollowOpenPayload(t *testing.T) {
	sess := followOpenPayload("session/follow", FollowAddr{Kind: "session", SessionId: "s1"})
	if !sess.Args.Request.AssistantStream {
		t.Errorf("assistantStream = false, want true")
	}
	if a := sess.Args.Request.Address; a.Kind != "session" || a.SessionId != "s1" {
		t.Errorf("address = %+v, want kind/session s1", a)
	}

	sub := followOpenPayload("session/follow", FollowAddr{Kind: "subagent", ParentSessionId: "p", ChildSessionId: "c", Mode: "m"})
	if sa := sub.Args.Request.Address; sa.Kind != "subagent" || sa.ParentSessionId != "p" || sa.ChildSessionId != "c" || sa.Mode != "m" {
		t.Errorf("subagent address = %+v, want p/c m", sa)
	}
	if !sub.Args.Request.AssistantStream {
		t.Errorf("subagent assistantStream = false, want true")
	}

	events := followOpenPayload("$events", FollowAddr{})
	if events.Args != (followOpenRequest{}) {
		t.Errorf("$events args = %+v, want empty", events.Args)
	}
}

// TestFollowOpenPayloadWireShape pins the marshaled JSON: the host's
// strict session/follow args descriptor takes assistantStream as a
// field OF request — a sibling drops the whole open (gateway/arguments-
// invalid, zero frames on the transcript stream).
func TestFollowOpenPayloadWireShape(t *testing.T) {
	b, err := json.Marshal(followOpenPayload("session/follow", FollowAddr{Kind: "session", SessionId: "s1"}))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"args":{"request":{"address":{"kind":"session","sessionId":"s1"},"assistantStream":true}}}`
	if string(b) != want {
		t.Errorf("payload = %s, want %s", b, want)
	}
	b, err = json.Marshal(followOpenPayload("$events", FollowAddr{}))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"args":{}}` {
		t.Errorf("$events payload = %s, want {\"args\":{}}", b)
	}
}

// TestMuxRouteErrorFrame pins the stream error re-emit: the host's error
// frame carries {code,message} FLAT on its error field (the gateway's
// RemoteStreamFailure) — decoding it as nested loses both and the
// user-facing notice prints "stream: " with nothing.
func TestMuxRouteErrorFrame(t *testing.T) {
	s, m := newMuxTest(t)
	m.route([]byte(`{"type":"error","streamId":"x1","error":{"code":"session/not-found","message":"no session x"}}`))
	frames := drainFrames(t, s)
	f := findFrame(frames, protocol.FStreamError)
	if f == nil {
		t.Fatalf("frames = %+v, want a stream/error frame", frames)
	}
	var errf protocol.StreamError
	if err := json.Unmarshal(f.Payload, &errf); err != nil {
		t.Fatal(err)
	}
	if errf.Error.Code != "session/not-found" || errf.Error.Message != "no session x" {
		t.Errorf("stream error = %+v, want the flat code/message decoded", errf.Error)
	}
}

// TestMuxReadyRecordsHostFacts pins the $events ready frame: the clientId
// and host home land on the shared conn (the result channel + describe use
// them).
func TestMuxReadyRecordsHostFacts(t *testing.T) {
	s, m := newMuxTest(t)
	m.emit(&muxSub{endpoint: "$events"}, "$events", []byte(`{"type":"ready","clientId":"cli-7","host":{"home":"/srv"}}`))
	if s.conn.ClientID() != "cli-7" {
		t.Fatalf("clientId = %q, want cli-7", s.conn.ClientID())
	}
	if s.conn.Home() != "/srv" {
		t.Fatalf("home = %q, want /srv", s.conn.Home())
	}
}

// TestMuxFollowEventReemits pins the transcript re-emit: a session/follow
// event frame becomes a legacy session/event DownlinkFrame for that
// session.
func TestMuxFollowEventReemits(t *testing.T) {
	s, m := newMuxTest(t)
	sub := &muxSub{endpoint: "session/follow", addr: FollowAddr{Kind: "session", SessionId: "s1"}}
	m.emit(sub, sub.endpoint, []byte(`{"type":"event","event":{"type":"session/title","seq":3,"time":1,"data":{"title":"t"}}}`))
	frames := drainFrames(t, s)
	f := findFrame(frames, "session/event")
	if f == nil {
		t.Fatalf("frames = %+v, want a session/event frame", frames)
	}
	if f.Event == nil || f.Sess != "s1" || f.Payload != nil {
		t.Errorf("follow event frame = %+v, want the decoded event carried", f)
	}
}

// TestMuxAssistantStreamReemitsChunks pins the chunk hot path: live model
// frames become session/event frames carrying the decoded event (plus the
// pre-decoded delta on chunks) — no JSON is produced for the pump to
// re-parse.
func TestMuxAssistantStreamReemitsChunks(t *testing.T) {
	s, m := newMuxTest(t)
	follow := &muxSub{endpoint: "session/follow", addr: FollowAddr{Kind: "session", SessionId: "s1"}}

	m.emit(follow, follow.endpoint, []byte(`{"type":"assistant-stream","frame":{"type":"start","attemptId":"a1","turn":2,"step":1,"time":10}}`))
	m.emit(follow, follow.endpoint, []byte(`{"type":"assistant-stream","frame":{"type":"chunk","attemptId":"a1","time":11,"chunk":{"type":"text-delta","index":0,"text":"hi"}}}`))
	m.emit(follow, follow.endpoint, []byte(`{"type":"assistant-stream","frame":{"type":"end","attemptId":"a1","time":12,"outcome":{"kind":"abandoned"}}}`))
	frames := drainFrames(t, s)
	var chunks, ends int
	for _, f := range frames {
		switch {
		case f.Event != nil && f.Event.Type == "assistant/chunk":
			chunks++
			if f.Sess != "s1" || f.Turn != 2 || f.Step != 1 || f.Payload != nil || f.Chunk == nil || f.Chunk.Type != "text-delta" || f.Chunk.Text != "hi" {
				t.Errorf("chunk frame = %+v (chunk %+v)", f, f.Chunk)
			}
		case f.Event != nil && f.Event.Type == "assistant/stream-end":
			ends++
			if f.Sess != "s1" || !contains(f.Event.Data, `"outcome":"abandoned"`) {
				t.Errorf("stream-end frame = %+v", f)
			}
		}
	}
	if chunks != 1 || ends != 1 {
		t.Fatalf("frames = %+v, want one chunk and one stream-end", frames)
	}
}

// TestMuxSnapshotSetsCursorAndSubscribed pins the follow snapshot: it
// records the tail cursor on the conn and emits the legacy subscribed
// watermark.
func TestMuxSnapshotSetsCursorAndSubscribed(t *testing.T) {
	s, m := newMuxTest(t)
	sub := &muxSub{endpoint: "session/follow", addr: FollowAddr{Kind: "session", SessionId: "s1"}}
	m.emit(sub, sub.endpoint, []byte(`{"type":"snapshot","header":{"id":"s1"},"cursor":42,"records":[]}`))
	if got := s.conn.Cursor("s1"); got != 42 {
		t.Fatalf("cursor = %d, want 42", got)
	}
	frames := drainFrames(t, s)
	if findFrame(frames, "session/subscribed") == nil {
		t.Fatalf("frames = %+v, want a session/subscribed frame", frames)
	}
}

// TestMuxApprovalJoinAcrossStreams pins the two-sided approval join: the
// session-log approval/asked (follow stream) and the answerable
// approval/request (the $events waterfall) arrive independently and only
// when both sides are in does the legacy approval/requested frame fire,
// carrying the waterfall's eventId as its rpcId and the asked's id as the
// approval id.
func TestMuxApprovalJoinAcrossStreams(t *testing.T) {
	s, m := newMuxTest(t)
	follow := &muxSub{endpoint: "session/follow", addr: FollowAddr{Kind: "session", SessionId: "s1"}}
	events := &muxSub{endpoint: "$events"}

	// Asked side first: parks, no answerable frame yet.
	m.emit(follow, follow.endpoint, []byte(`{"type":"event","event":{"type":"approval/asked","seq":5,"time":1,"data":{"id":"a1","toolName":"bash","callId":"c1","reason":"needs write"}}}`))
	drainFrames(t, s) // (drops the transcript session/event frame)

	// Waterfall side: completes the join → the answerable frame.
	m.emit(events, events.endpoint, []byte(`{"type":"waterfall","event":"approval/request","eventId":"evt-9","agentId":"s1","request":{"toolName":"bash","callId":"c1","reason":"needs write"}}`))
	frames := drainFrames(t, s)
	f := findFrame(frames, "approval/requested")
	if f == nil {
		t.Fatalf("frames = %+v, want an approval/requested frame", frames)
	}
	if f.RpcId != "evt-9" {
		t.Fatalf("rpcId = %q, want the waterfall eventId evt-9", f.RpcId)
	}
	if f.Payload == nil || !contains(f.Payload, `"approvalId":"a1"`) {
		t.Fatalf("payload = %s, want approvalId a1", f.Payload)
	}
}

// TestMuxControlBaselineReemits pins the global control baseline: queues,
// jobs, and per-session projection values each become their legacy frames.
func TestMuxControlBaselineReemits(t *testing.T) {
	s, m := newMuxTest(t)
	sub := &muxSub{endpoint: "session/control"}
	m.emit(sub, sub.endpoint, []byte(`{"type":"baseline","value":{"queues":{"s1":[{"id":"q1","placement":"queued","message":{"id":"q1","content":[{"type":"text","text":"hi"}]}}]},"jobs":{"s1":[]},"projections":{"s1":{"asOfSeq":9,"values":{"title":"t"}}}}}`))
	frames := drainFrames(t, s)
	if findFrame(frames, "session/queue") == nil {
		t.Fatalf("frames = %+v, want a session/queue frame", frames)
	}
	if findFrame(frames, "session/projection") == nil {
		t.Fatalf("frames = %+v, want a session/projection frame", frames)
	}
}

// TestMuxControlProjectionChangeReemits pins the live projection change
// frame: one committed event carries every moved key under changes (the
// value under val, the seq shared). Each change must become its own
// legacy projection frame, or the bottom bar's permission chip stays
// stale after a ctrl+p cycle.
func TestMuxControlProjectionChangeReemits(t *testing.T) {
	s, m := newMuxTest(t)
	sub := &muxSub{endpoint: "session/control"}
	m.emit(sub, sub.endpoint, []byte(`{"type":"projection","sessionId":"s1","seq":6,"changes":[{"key":"permissions","val":{"currentValue":"danger-full-access"}},{"key":"inbox","val":{"next-turn":[]}}]}`))
	frames := drainFrames(t, s)
	var perms [][]byte
	for _, f := range frames {
		if f.Kind == "session/projection" && contains(f.Payload, `"key":"permissions"`) {
			perms = append(perms, f.Payload)
		}
	}
	if len(perms) != 1 {
		t.Fatalf("frames = %+v, want one permissions projection frame", frames)
	}
	if !contains(perms[0], `"currentValue":"danger-full-access"`) || !contains(perms[0], `"seq":6`) {
		t.Fatalf("payload = %s, want the danger-full-access value at seq 6", perms[0])
	}
}

// TestMuxWorkspaceBaselineFeedsMirror pins the workspace/follow baseline:
// it lands on the shared conn's registry mirror (workspace.list reads it).
func TestMuxWorkspaceBaselineFeedsMirror(t *testing.T) {
	s, m := newMuxTest(t)
	sub := &muxSub{endpoint: "workspace/follow"}
	m.emit(sub, sub.endpoint, []byte(`{"type":"baseline","value":{"items":[{"workspaceId":"w1","path":"/a","title":"a","sessionIds":[]}],"archivedSessionIds":["s9"]}}`))
	items, archived, ok := s.conn.WorkspaceBaseline(t.Context())
	if !ok {
		t.Fatalf("workspace baseline not installed")
	}
	if len(items) != 1 || items[0].WorkspaceId != "w1" {
		t.Fatalf("items = %+v, want the w1 row", items)
	}
	if len(archived) != 1 || archived[0] != "s9" {
		t.Fatalf("archived = %+v, want s9", archived)
	}
}

func contains(b []byte, sub string) bool {
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == sub {
			return true
		}
	}
	return false
}
