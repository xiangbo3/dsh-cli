// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package client

import (
	"context"
	"strings"
	"testing"

	"dsh-cli/internal/protocol"
)

// dialFake exchanges the launch token and returns a client on the fake
// gated host.
func dialFake(t *testing.T, f *fakeNewHost) *Client {
	t.Helper()
	c := New(f.URL)
	c.conn.SetToken("tok")
	if err := c.conn.Exchange(context.Background(), c.http); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	return c
}

func fakeArgLog(f *fakeNewHost) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.argLog, " | ")
}

// TestModelsOnGen02Host pins the renamed-route fallback: a gated 0.2
// host has no models/catalog (that is 0.3's name) and answers the
// catalog under session/modelCatalog. The miss must land the models,
// not surface the 404 — this is the "/model 获取模型列表 http 404" on
// a 0.2 host.
func TestModelsOnGen02Host(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	f.gen02 = true
	c := dialFake(t, f)
	m, err := c.Models(context.Background(), "s1")
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(m.Groups) != 1 || m.Groups[0].Models[0].Id != "chat" {
		t.Fatalf("models = %+v, want the catalog the 0.2 host answers", m)
	}
	if m.Current.Model != "chat" {
		t.Fatalf("current = %+v, want the catalog default", m.Current)
	}
	log := fakeArgLog(f)
	if !strings.Contains(log, "models/catalog") || !strings.Contains(log, "session/modelCatalog {}") {
		t.Fatalf("host saw %q, want the 404 miss then the old-name retry", log)
	}
}

// TestModelsOnGen03Host pins the preference: a 0.3 host answers the
// current name, so the old spelling is never sent.
func TestModelsOnGen03Host(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	c := dialFake(t, f)
	if _, err := c.Models(context.Background(), "s1"); err != nil {
		t.Fatalf("Models: %v", err)
	}
	log := fakeArgLog(f)
	if !strings.Contains(log, "models/catalog") {
		t.Fatalf("host saw %q, want the current name", log)
	}
	if strings.Contains(log, "session/modelCatalog") {
		t.Fatalf("host saw %q, want no fallback when the current name answers", log)
	}
}

// TestInterruptOnGen02Host pins the interrupt fallback: 0.2 answers
// subagents/interruptByParent with the full old payload (0.3's
// interruptByUser takes the child id alone).
func TestInterruptOnGen02Host(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	f.gen02 = true
	c := dialFake(t, f)
	if err := c.SubagentInterrupt(context.Background(), "p1", "c1"); err != nil {
		t.Fatalf("SubagentInterrupt: %v", err)
	}
	log := fakeArgLog(f)
	if !strings.Contains(log, `subagents/interruptByParent {"parentSessionId":"p1","childSessionId":"c1","mode":"continuable"}`) {
		t.Fatalf("host saw %q, want interruptByParent with the full old args", log)
	}
}

// TestDescribeOnGen02Host pins the composed host.describe: both raw
// posts (the catalog default and the desktop-open probe) fall back to
// their 0.2 names and the snapshot lands complete.
func TestDescribeOnGen02Host(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	f.gen02 = true
	c := dialFake(t, f)
	h, err := c.Describe(context.Background())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if h.Provider != "deepseek" || h.Model != "chat" {
		t.Fatalf("host = %+v, want the catalog default", h)
	}
	if !h.CanOpenPath {
		t.Fatalf("canOpenPath = false, want the 0.2 probe answer")
	}
	log := fakeArgLog(f)
	for _, want := range []string{"session/modelCatalog", "session/canOpenWorkspacePath"} {
		if !strings.Contains(log, want) {
			t.Fatalf("host saw %q, want %s", log, want)
		}
	}
}

// TestDiscoverModelsOnGen02Host pins that the discovery route needs no
// fallback: llm/discoverModels exists on both gated generations, so
// one call answers and no legacy retry follows.
func TestDiscoverModelsOnGen02Host(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	f.gen02 = true
	c := dialFake(t, f)
	if _, err := c.DiscoverModels(context.Background(), "llm-deepseek",
		protocol.DiscoverRequest{Provider: "deepseek"}); err != nil {
		t.Fatalf("DiscoverModels: %v", err)
	}
	log := fakeArgLog(f)
	if strings.Count(log, "llm/discoverModels") != 1 {
		t.Fatalf("host saw %q, want exactly one discoverModels call", log)
	}
}
