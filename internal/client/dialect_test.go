// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dsh-cli/internal/protocol"

	"github.com/coder/websocket"
)

// fakeNewHost is a hermetic stand-in for the cookie-gated (new) web build:
// the index 401s without a cookie, the launch-token exchange mints one, and
// every /api surface (HTTP + the remote.mux WS) gates on it.
type fakeNewHost struct {
	*httptest.Server
	token  string
	minted string

	mu      sync.Mutex
	argLog  []string // "<method> <args-json>" per unary hit
	pageSeq int64    // the session log tail seq the page endpoint sees

	gen02 bool // answer as a gated 0.2 host: 404 the routes 0.3 renamed

	selectModel any // the session/selectModel reply (default: {})
	resultReply any // the $events/result reply (default: {"ok":true})
}

func newFakeNewHost(t *testing.T, token string) *fakeNewHost {
	t.Helper()
	f := &fakeNewHost{token: token}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handle(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

// cookieValue returns the exchanged cookie ("name=value") or "" before
// exchange.
func (f *fakeNewHost) cookieValue() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.minted
}

func (f *fakeNewHost) handle(w http.ResponseWriter, r *http.Request) {
	// The index: the cookie gate's 401 and the launch-token mint.
	if r.URL.Path == "/" {
		if r.URL.Query().Has("token") {
			if r.URL.Query().Get("token") != f.token {
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, "stale token")
				return
			}
			if strings.Contains(r.Header.Get("Cookie"), "dsh-auth-") {
				w.WriteHeader(http.StatusBadRequest) // a cookie on the mint is a client bug
				return
			}
			name := "dsh-auth-" + fakeAuthority(r)
			val := "v1.test.sig"
			f.mu.Lock()
			f.minted = name + "=" + val
			c := f.minted
			f.mu.Unlock()
			w.Header().Set("Set-Cookie", c+"; Max-Age=2592000; Path=/; HttpOnly; SameSite=Strict")
			w.Header().Set("Location", "/")
			w.WriteHeader(http.StatusSeeOther)
			return
		}
		if strings.Contains(r.Header.Get("Cookie"), "dsh-auth-") {
			io.WriteString(w, "<html/>") // a valid cookie answers the index
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "dsh web authentication required")
		return
	}
	if r.URL.Path == "/api/remote.mux" {
		f.mux(w, r)
		return
	}
	// Unary: gate on the minted cookie, then answer by method.
	f.mu.Lock()
	want := f.minted
	f.mu.Unlock()
	if !hasCookie(r.Header.Get("Cookie"), want) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "unauthorized")
		return
	}
	var env protocol.Envelope
	if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var ap struct {
		Args json.RawMessage `json:"args"`
	}
	_ = json.Unmarshal(env.Payload, &ap)
	f.mu.Lock()
	f.argLog = append(f.argLog, env.Method+" "+string(ap.Args))
	f.mu.Unlock()
	f.unary(w, env, r)
}

// mux serves the remote.mux downlink: $events ready + a session/follow
// snapshot (its cursor feeds the page endpoint's throughSeq).
func (f *fakeNewHost) mux(w http.ResponseWriter, r *http.Request) {
	if !hasCookie(r.Header.Get("Cookie"), f.cookieValue()) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close(websocket.StatusNormalClosure, "")
	send := func(v any) {
		b, _ := json.Marshal(v)
		_ = c.Write(r.Context(), websocket.MessageText, b)
	}
	for {
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var msg struct {
			Type     string `json:"type"`
			StreamId string `json:"streamId"`
			Endpoint string `json:"endpoint"`
			Payload  struct {
				Args struct {
					Request struct {
						Address struct {
							SessionId string `json:"sessionId"`
						} `json:"address"`
					} `json:"request"`
				} `json:"args"`
			} `json:"payload"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		if msg.Type != "open" {
			continue
		}
		switch msg.Endpoint {
		case "$events":
			send(map[string]any{"type": "item", "streamId": msg.StreamId, "value": map[string]any{
				"type": "ready", "clientId": "cli-1", "host": map[string]any{"home": "/tmp/fakehome"},
			}})
		case "session/follow":
			// "missing" answers like the gateway rejects an unknown
			// session: a flat error frame (no snapshot ever arrives).
			if msg.Payload.Args.Request.Address.SessionId == "missing" {
				send(map[string]any{"type": "error", "streamId": msg.StreamId, "error": map[string]any{
					"code": "session/not-found", "message": "session missing not found",
				}})
				continue
			}
			f.mu.Lock()
			seq := f.pageSeq
			f.mu.Unlock()
			send(map[string]any{"type": "item", "streamId": msg.StreamId, "value": map[string]any{
				"type":   "snapshot",
				"header": map[string]any{"id": "s1", "createdAt": 1, "cwd": "/tmp"},
				"cursor": seq,
				"records": []any{
					map[string]any{"type": "event", "event": map[string]any{"type": "session/title", "seq": seq, "time": 1, "data": map[string]any{"title": "t"}}},
				},
			}})
		}
	}
}

// unary answers the new-build method names (the dot→slash rename).
func (f *fakeNewHost) unary(w http.ResponseWriter, env protocol.Envelope, r *http.Request) {
	var ap struct {
		Args json.RawMessage `json:"args"`
	}
	_ = json.Unmarshal(env.Payload, &ap)
	// The route generations: 0.3 renamed the catalog, the interrupt, and
	// the desktop-open pair; each build 404s the other generation's
	// spelling (the fallback under test).
	switch env.Method {
	case "models/catalog", "subagents/interruptByUser", "desktopFiles/canOpen", "desktopFiles/open":
		if f.gen02 {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "not found")
			return
		}
	case "session/modelCatalog", "subagents/interruptByParent", "session/canOpenWorkspacePath", "session/openWorkspacePath":
		if !f.gen02 {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "not found")
			return
		}
	}
	var value any
	switch env.Method {
	case "models/catalog":
		value = map[string]any{"default": map[string]any{"provider": "deepseek", "model": "chat"}}
	case "session/modelCatalog":
		value = map[string]any{
			"default": map[string]any{"provider": "deepseek", "model": "chat"},
			"groups": []any{map[string]any{"id": "deepseek", "name": "DeepSeek", "models": []any{
				map[string]any{"id": "chat", "name": "DeepSeek Chat"},
			}}},
		}
	case "subagents/interruptByParent":
		value = map[string]any{"accepted": true}
	case "llm/discoverModels":
		value = []any{}
	case "session/canOpenWorkspacePath":
		value = true
	case "session/selectModel":
		f.mu.Lock()
		v := f.selectModel
		f.mu.Unlock()
		if v == nil {
			v = map[string]any{}
		}
		value = v
	case "desktopFiles/canOpen":
		value = true
	case "session/list":
		value = protocol.SessionListResponse{Items: []protocol.SessionSummary{{SessionId: "s1", UpdatedAt: 5, Running: false}}}
	case "session/page":
		var req struct {
			Args struct {
				Request struct {
					ThroughSeq int64 `json:"throughSeq"`
					Address    struct {
						SessionId string `json:"sessionId"`
					} `json:"address"`
				} `json:"request"`
			} `json:"args"`
		}
		_ = json.Unmarshal(ap.Args, &req)
		value = map[string]any{
			"records": []any{
				map[string]any{"type": "event", "event": map[string]any{"type": "session/title", "seq": req.Args.Request.ThroughSeq, "time": 1, "data": map[string]any{"title": "t"}}},
			},
			"hasMore": false,
		}
	case "$events/result":
		f.mu.Lock()
		rr := f.resultReply
		f.mu.Unlock()
		if rr != nil {
			value = rr
		} else {
			value = map[string]any{"ok": true}
		}
	case "agentPresets/select":
		value = "minimal"
	case "permissionPresets/catalog":
		value = map[string]any{
			"options": []any{
				map[string]any{"value": "workspace-write", "name": "workspace-write"},
				map[string]any{"value": "danger-full-access", "name": "Full access"},
			},
			"defaultOptions": []any{
				map[string]any{"value": "workspace-write", "name": "workspace-write"},
			},
			"defaultPreset": "workspace-write",
		}
	case "commands/execute":
		value = map[string]any{
			"commandId": "cmd-1",
			"result":    map[string]any{"kind": "success", "text": "preset workspace-write"},
		}
	default:
		value = map[string]any{}
	}
	b, _ := json.Marshal(value)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(protocol.Envelope{
		Type:   protocol.TypeServerResponse,
		RpcId:  env.RpcId,
		Result: &protocol.Result{Ok: true, Value: b},
	})
}

func fakeAuthority(r *http.Request) string {
	return r.Host
}

func hasCookie(header, want string) bool {
	if want == "" {
		return false
	}
	for _, kv := range strings.Split(header, ";") {
		kv = strings.TrimSpace(kv)
		if kv == want {
			return true
		}
	}
	return false
}

// TestDialectDetect pins the probe: a 401 index is the new (cookie-gated)
// build, a 200 index is the legacy build.
func TestDialectDetect(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	conn := ConnFor(f.URL)
	d, err := conn.Detect(context.Background(), f.Client())
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if d != DialectNew {
		t.Fatalf("dialect = %v, want DialectNew", d)
	}

	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "<html/>")
	}))
	defer legacy.Close()
	ld, _ := ConnFor(legacy.URL).Detect(context.Background(), legacy.Client())
	if ld != DialectOld {
		t.Fatalf("legacy dialect = %v, want DialectOld", ld)
	}
}

// TestDialectDetectGatePage pins the 0.3 gate: the index 401 answers an
// HTML sign-in page whose token form sits past a kilobyte of styles.
// Reading only the head (or matching only the plain-text line) reads
// the gate as legacy and the whole boot misses the cookie exchange.
func TestDialectDetectGatePage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `<!doctype html><html><head><title>Connect to this Host</title><style>`)
		io.WriteString(w, strings.Repeat("/* css */", 600)) // push the body past 1KB
		io.WriteString(w, `</style></head><body><main><section id="auth-card">`+
			`<form id="token-form" action="./" method="get"><input name="token">`+
			`</form></section></main></body></html>`)
	}))
	defer srv.Close()
	d, err := ConnFor(srv.URL).Detect(context.Background(), srv.Client())
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if d != DialectNew {
		t.Fatalf("dialect = %v, want DialectNew off the sign-in page", d)
	}
}

// TestDetectBootWindow pins the gated build's boot window: the web
// server listens before its routes are claimed and answers the bare
// index with 404, only the later probe hits the gate. A probe inside
// the window must leave the dialect UNDECIDED (an error for the caller's
// backoff) — pinning the legacy generation off the 404 strands the boot
// on the old wire, because the first detector wins and is never reset.
func TestDetectBootWindow(t *testing.T) {
	window := make(chan struct{}) // open: the 404 window; closed: the gate is up
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-window:
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, "dsh web authentication required")
	}))
	defer srv.Close()
	conn := ConnFor(srv.URL)

	if d, err := conn.Detect(context.Background(), srv.Client()); err == nil || d != 0 {
		t.Fatalf("window probe = (%v, %v), want undecided (0, err)", d, err)
	}
	close(window)
	d, err := conn.Detect(context.Background(), srv.Client())
	if err != nil {
		t.Fatalf("settled probe: %v", err)
	}
	if d != DialectNew {
		t.Fatalf("dialect = %v, want DialectNew once the gate settles", d)
	}
}

// TestCookieExchange pins the mint: the token GET returns the 303 and the
// dsh-auth-* cookie, which the conn then holds.
func TestCookieExchange(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	conn := ConnFor(f.URL)
	conn.SetToken("tok")
	if err := conn.Exchange(context.Background(), f.Client()); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	ck := conn.Cookie()
	if !strings.HasPrefix(ck, "dsh-auth-") || !strings.Contains(ck, "=") {
		t.Fatalf("cookie = %q, want a dsh-auth-* name=value", ck)
	}
}

// TestCallNewDialect pins the unary translation end to end: the host sees
// the slash method + the minted cookie, and the facade decodes the value.
func TestCallNewDialect(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	c := New(f.URL)
	c.conn.SetToken("tok")
	if err := c.conn.Exchange(context.Background(), c.http); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	got, err := c.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].SessionId != "s1" {
		t.Fatalf("items = %+v, want the one s1 row", got.Items)
	}
	f.mu.Lock()
	joined := strings.Join(f.argLog, " | ")
	f.mu.Unlock()
	if !strings.Contains(joined, "session/list") {
		t.Fatalf("host saw %q, want the session/list endpoint", joined)
	}
	// The reserved empty-list slot must ride the args wrapper.
	if !strings.Contains(joined, `session/list {"_request":{}}`) {
		t.Fatalf("session/list args = %q, want the _request slot", joined)
	}
}

// TestCall401Retry pins the re-exchange path: a request that 401s (a stale
// or absent cookie) clears with one exchange + retry.
func TestCall401Retry(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	// Start with no cookie held: the first list 401s, the retry (after
	// exchange) lands.
	c := New(f.URL)
	c.conn.SetToken("tok")
	got, err := c.ListSessions(context.Background())
	if err != nil {
		t.Fatalf("ListSessions (should 401 then re-exchange + retry): %v", err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("items = %+v, want the s1 row", got.Items)
	}
}

// TestHistoryThroughSeq pins the page cursor: the tail seq the page request
// carries comes from a follow snapshot (via the throwaway peek when no live
// follow has landed).
func TestHistoryThroughSeq(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	f.mu.Lock()
	f.pageSeq = 42
	f.mu.Unlock()
	c := New(f.URL)
	c.conn.SetToken("tok")
	if err := c.conn.Exchange(context.Background(), c.http); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	resp, err := c.History(context.Background(), "s1", 0, 120)
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	if len(resp.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(resp.Events))
	}
	f.mu.Lock()
	log := strings.Join(f.argLog, " | ")
	f.mu.Unlock()
	if !strings.Contains(log, `"throughSeq":42`) {
		t.Fatalf("page request = %q, want throughSeq 42 from the follow snapshot", log)
	}
}

// TestHistoryPeekFollowErrorFrame pins the throwaway peek's fast fail:
// an error frame on the peek stream must surface the host's cause
// immediately (an unhandled frame stalled the read to its deadline and
// reported a context error instead).
func TestHistoryPeekFollowErrorFrame(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	c := New(f.URL)
	c.conn.SetToken("tok")
	if err := c.conn.Exchange(context.Background(), c.http); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	start := time.Now()
	cur, err := c.peekFollow(context.Background(), "missing")
	if err == nil {
		t.Fatalf("peekFollow = %d, nil error, want the host's not-found cause", cur)
	}
	if !strings.Contains(err.Error(), "session/not-found") || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("peekFollow error = %v, want the host code and message", err)
	}
	if d := time.Since(start); d > 1*time.Second {
		t.Fatalf("peekFollow took %s, want the error frame to fail fast (not the read deadline)", d)
	}
}

// TestRespondNewDialect pins the answer channel: an approval answer posts
// to $events/result with the clientId + eventId and the outcome string.
func TestRespondNewDialect(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	c := New(f.URL)
	c.conn.SetToken("tok")
	if err := c.conn.Exchange(context.Background(), c.http); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	c.conn.SetHostFacts("cli-1", "/tmp")
	err := c.Respond(context.Background(), "evt-9", protocol.ApprovalResponse{
		SessionId: "s1", ApprovalId: "a1", Outcome: "allowed-once",
	})
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	f.mu.Lock()
	log := strings.Join(f.argLog, " | ")
	f.mu.Unlock()
	if !strings.Contains(log, "$events/result") ||
		!strings.Contains(log, `"clientId":"cli-1"`) ||
		!strings.Contains(log, `"eventId":"evt-9"`) ||
		!strings.Contains(log, "allowed-once") {
		t.Fatalf("$events/result = %q, want clientId+eventId+outcome", log)
	}
}

// TestRespondNewQuestion pins the question answer channel against the
// modal's pointer payload: the new host's tool reads result.answers
// directly, so the legacy envelope (sessionId + answer slot) must not
// ride the $events/result value — only the unwrapped answer list.
func TestRespondNewQuestion(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	c := New(f.URL)
	c.conn.SetToken("tok")
	if err := c.conn.Exchange(context.Background(), c.http); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	c.conn.SetHostFacts("cli-1", "/tmp")
	ans := &protocol.QuestionAnswer{SessionId: "s1"}
	ans.Answer.Answers = []protocol.QuestionAnswerItem{
		{Id: "q1", Selected: []string{"选项 A"}},
		{Id: "q2", Selected: []string{}, Custom: "自己填的"},
	}
	if err := c.Respond(context.Background(), "evt-q", ans); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	f.mu.Lock()
	log := strings.Join(f.argLog, " | ")
	f.mu.Unlock()
	if !strings.Contains(log, `"clientId":"cli-1"`) ||
		!strings.Contains(log, `"eventId":"evt-q"`) ||
		!strings.Contains(log, `"answers":[{"id":"q1","selected":["选项 A"]},{"id":"q2","selected":[],"custom":"自己填的"}]`) {
		t.Fatalf("$events/result = %q, want the unwrapped answer list", log)
	}
	if strings.Contains(log, `"answer":{"answers"`) || strings.Contains(log, `"sessionId":"s1"`) {
		t.Fatalf("$events/result = %q, legacy envelope must not ride the new channel", log)
	}
}
