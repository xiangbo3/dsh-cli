// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package webhost

import (
	"strings"
	"testing"
)

// TestMaskTokenRedactsLaunch pins the failure-report hygiene: the boot
// error carries the child log tail, which holds the printed launch URL —
// the token must not escape the 0600 log into stderr pipes and pasted
// bug reports (W3, audit F-11e2c7b03e / X-0f0ccbeca3).
func TestMaskTokenRedactsLaunch(t *testing.T) {
	in := "open http://127.0.0.1:3080/?token=roMyBl-z_9AB to connect\x1b[31mred"
	got := maskToken(in)
	if strings.Contains(got, "roMyBl") {
		t.Fatalf("token survived redaction: %q", got)
	}
	if !strings.Contains(got, "token=…") {
		t.Fatalf("redaction marker missing: %q", got)
	}
	for _, r := range got {
		if r == 0x1b {
			t.Fatalf("control byte left in report: %q", got)
		}
	}
	if !strings.Contains(got, "connect") {
		t.Fatalf("diagnostics lost: %q", got)
	}
}
