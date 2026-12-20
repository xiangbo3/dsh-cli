// Built with AI-assisted development (DeepSeek Harness)
// Copyright (C) 2026 xiangbo3

package client

import (
	"context"
	"strings"
	"testing"

	"dsh-cli/internal/protocol"
)

// TestRespondNewDialectReceipt pins the accept-receipt check: the new
// gateway may ride a rejected answer inside a 200 + ok envelope, and the
// unchecked receipt would settle the modal locally while the host is
// still waiting (the operator's verdict silently lost).
func TestRespondNewDialectReceipt(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	f.mu.Lock()
	f.resultReply = map[string]any{"accepted": false, "reason": "event already answered"}
	f.mu.Unlock()
	c := New(f.URL)
	c.conn.SetToken("tok")
	if err := c.conn.Exchange(context.Background(), c.http); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	c.conn.SetHostFacts("cli-1", "/tmp")
	err := c.Respond(context.Background(), "evt-9", protocol.ApprovalResponse{
		SessionId: "s1", ApprovalId: "a1", Outcome: "allowed-once",
	})
	if err == nil {
		t.Fatal("Respond = nil, want the rejected receipt")
	}
	if !strings.Contains(err.Error(), "event already answered") {
		t.Fatalf("Respond = %q, want the receipt reason to surface", err)
	}
}

// TestRespondNewDialectReceiptAccepted pins the happy path: an accepted
// (or receipt-less) reply settles without error.
func TestRespondNewDialectReceiptAccepted(t *testing.T) {
	f := newFakeNewHost(t, "tok")
	f.mu.Lock()
	f.resultReply = map[string]any{"accepted": true}
	f.mu.Unlock()
	c := New(f.URL)
	c.conn.SetToken("tok")
	if err := c.conn.Exchange(context.Background(), c.http); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	c.conn.SetHostFacts("cli-1", "/tmp")
	if err := c.Respond(context.Background(), "evt-9", protocol.ApprovalResponse{
		SessionId: "s1", ApprovalId: "a1", Outcome: "allowed-once",
	}); err != nil {
		t.Fatalf("Respond = %v, want the accepted receipt to settle", err)
	}
}
