// Built with AI-assisted development (DeepSeek Harness)
// Copyright (C) 2026 xiangbo3

package client

import (
	"encoding/json"
	"reflect"
	"testing"
)

// jsonEqual deep-compares two JSON documents (both sides decode into
// maps: key order and number formatting normalize out).
func jsonEqual(t *testing.T, got []byte, want any) bool {
	t.Helper()
	var gm map[string]any
	if err := json.Unmarshal(got, &gm); err != nil {
		t.Fatalf("decode got %s: %v", got, err)
	}
	wb, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal want: %v", err)
	}
	var wm map[string]any
	if err := json.Unmarshal(wb, &wm); err != nil {
		t.Fatalf("decode want %s: %v", wb, err)
	}
	if !reflect.DeepEqual(gm, wm) {
		t.Logf("got:  %s", got)
		t.Logf("want: %s", wb)
		return false
	}
	return true
}

// legacyHistoryArgs is the pre-struct session.history args (the P2-7 map
// form): beforeSeq / maxMessages ride only when the caller set them.
func legacyHistoryArgs(sid string, before int64, max int) map[string]any {
	req := map[string]any{
		"address":    map[string]any{"kind": "session", "sessionId": sid},
		"throughSeq": 0,
	}
	if before > 0 {
		req["beforeSeq"] = before
	}
	if max > 0 {
		req["maxMessages"] = max
	}
	return map[string]any{"request": req}
}

// TestNewArgsSessionHistory pins the HistoryRequest rewrite against the
// legacy map output: same document, modulo key order.
func TestNewArgsSessionHistory(t *testing.T) {
	cases := []struct {
		sid    string
		before int64
		max    int
	}{
		{"s1", 0, 0},
		{"s1", 42, 0},
		{"s1", 0, 120},
		{"s2", 42, 120},
	}
	for _, c := range cases {
		raw, _ := json.Marshal(map[string]any{
			"sessionId": c.sid, "beforeSeq": c.before, "maxMessages": c.max,
		})
		got, err := newArgs("session.history", raw, "rpc-1")
		if err != nil {
			t.Fatalf("session.history(%+v): %v", c, err)
		}
		if !jsonEqual(t, got, map[string]any{"args": legacyHistoryArgs(c.sid, c.before, c.max)}) {
			t.Errorf("session.history(%+v) mismatch", c)
		}
	}
}

// TestNewArgsSubagentHistory pins the SubagentAddress + HistoryRequest
// rewrite: the address always carries its four keys (the legacy map did
// too), beforeSeq rides when the pointer is set, maxMessages when >0.
func TestNewArgsSubagentHistory(t *testing.T) {
	wantReq := func(before *int64, max int) map[string]any {
		req := map[string]any{
			"address": map[string]any{
				"kind": "subagent", "parentSessionId": "p1",
				"childSessionId": "c1", "mode": "continuable",
			},
			"throughSeq": 0,
		}
		if before != nil {
			req["beforeSeq"] = *before
		}
		if max > 0 {
			req["maxMessages"] = max
		}
		return req
	}
	b := int64(7)
	for _, c := range []struct {
		before *int64
		max    int
	}{
		{nil, 0},
		{&b, 0},
		{nil, 50},
		{&b, 50},
	} {
		in := map[string]any{
			"parentSessionId": "p1", "childSessionId": "c1", "mode": "continuable",
			"maxMessages": c.max,
		}
		if c.before != nil {
			in["beforeSeq"] = *c.before
		}
		raw, _ := json.Marshal(in)
		got, err := newArgs("subagent.history", raw, "rpc-1")
		if err != nil {
			t.Fatalf("subagent.history(%v, %d): %v", c.before, c.max, err)
		}
		if !jsonEqual(t, got, map[string]any{"args": map[string]any{"request": wantReq(c.before, c.max)}}) {
			t.Errorf("subagent.history(%v, %d) mismatch", c.before, c.max)
		}
	}
}

// TestNewArgsDiscover pins the DiscoverArgs rewrite: settingsNs plus the
// pass-through request body, the same document as the legacy map.
func TestNewArgsDiscover(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"settingsNs": "ns1",
		"request":    map[string]any{"provider": "deepseek", "api": "openai-chat"},
	})
	got, err := newArgs("llm.discoverModels", raw, "rpc-1")
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(t, got, map[string]any{"args": map[string]any{
		"settingsNs": "ns1",
		"request":    map[string]any{"provider": "deepseek", "api": "openai-chat"},
	}}) {
		t.Fatal("llm.discoverModels mismatch")
	}
	// An empty request still rides as an empty object (both sides).
	raw2, _ := json.Marshal(map[string]any{"settingsNs": "ns2"})
	got2, err := newArgs("llm.discoverModels", raw2, "rpc-2")
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(t, got2, map[string]any{"args": map[string]any{
		"settingsNs": "ns2",
		"request":    map[string]any{},
	}}) {
		t.Fatal("llm.discoverModels (empty request) mismatch")
	}
}

// TestNewArgsInterrupt pins the 0.3 wire change: interruptByUser takes
// the child id alone (parentSessionId + mode dropped — the legacy shape
// would fail the strict args check).
func TestNewArgsInterrupt(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{
		"childSessionId": "c1", "parentSessionId": "p1", "mode": "continuable",
	})
	got, err := newArgs("subagent.interrupt", raw, "rpc-1")
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(t, got, map[string]any{"args": map[string]any{"childSessionId": "c1"}}) {
		t.Fatalf("subagent.interrupt = %s, want the child id alone", got)
	}
}

// TestPeekFollowOpenFrame pins the typed open frame byte-for-byte: the
// peek takes no assistant stream, so the flag rides omitted (absent
// reads false on the host) — exactly the legacy map's shape.
func TestPeekFollowOpenFrame(t *testing.T) {
	body := mustJSON(muxMsg{
		Type:     "open",
		StreamId: "peek",
		Endpoint: "session/follow",
		Payload: mustJSON(followOpenArgs{Args: followOpenRequest{
			Request: &followOpenReqBody{Address: followAddress{Kind: "session", SessionId: "s1"}},
		}}),
	})
	want := `{"type":"open","streamId":"peek","endpoint":"session/follow","payload":{"args":{"request":{"address":{"kind":"session","sessionId":"s1"}}}}}`
	if string(body) != want {
		t.Fatalf("open frame = %s, want %s", body, want)
	}
}

// TestFollowOpenPayloadWire pins the non-follow wire shape: $events and
// friends take no request, so the payload is exactly {"args":{}} (a
// zero-value struct must not leak an empty request/address).
func TestFollowOpenPayloadWire(t *testing.T) {
	for _, ep := range []string{"$events", "session/control", "workspace/follow"} {
		if got := string(mustJSON(followOpenPayload(ep, FollowAddr{}))); got != `{"args":{}}` {
			t.Errorf("%s open payload = %s, want {\"args\":{}}", ep, got)
		}
	}
}

// TestMustJSON pins the failure path: a marshal bug logs and rides null
// (the frame slot stays valid JSON) instead of dropping the frame.
func TestMustJSON(t *testing.T) {
	got := mustJSON(map[string]int{"a": 1})
	if string(got) != `{"a":1}` {
		t.Fatalf("mustJSON(map) = %s", got)
	}
	got = mustJSON(struct {
		C chan int `json:"c"`
	}{C: make(chan int)})
	if string(got) != "null" {
		t.Fatalf("mustJSON(chan) = %s, want null", got)
	}
}
