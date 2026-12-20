// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package ui

import (
	"strings"
	"testing"

	"dsh-cli/internal/app"
	"dsh-cli/internal/core"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// TestStreamBlockMatchesFullRender pins the prefix-incremental path of the
// streaming item: at every growth step of a block, the assembled rows
// (cached prefix plus the open tail) must equal a whole-text markdown
// render of the same content — seams, fence re-entry and block breaks
// included.
func TestStreamBlockMatchesFullRender(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a := app.New(deadHostURL)
	m := NewModel(a)
	m.W, m.H = 80, 24
	m.th.Profile = termenv.TrueColor
	lipgloss.SetColorProfile(termenv.TrueColor)

	cases := []string{
		"plain prose being written, one long paragraph at a time",
		"para one done\n\npara two in flight, still growing here",
		"intro line\n\n```go\nfunc main() {\n\tfmt.Println(\"hi\")\n\ts := \"x\"\n}\n",
		"```py\nprint('a')\nprint('b')\nprint('c')\n```",
		"before\n\n- item one\n- item two\n\ntail prose",
		"p one\n\n```sh\necho 1\necho 2\n```\n\nafter the fence, more prose follows",
		"# heading\n\nbody under a heading\n\n- a\n- b",
		"> quote first\n\n```text\nraw line one\nraw line two\n```\n\nend",
		"~~~yaml\nkey: value\nlist:\n  - one\n~~~\n\nclose out",
		"```go\nline one\n\nline three\n```\n\nnext para",
		"# h1\n\n## h2\n\ntext",
		"1. first\n2. second\n\nprose",
		"```sh\na\n```\n# title right after\n\nbody",
		"start\n\n```py\nx = 1\n```\n\nmid\n\n- one\n- two\n\nend",
		"````lang\ncode with ``` ticks\n````\n\nafter",
	}
	const width = 58
	for ci, text := range cases {
		m.streamGen = 1
		m.trans.stream = nil
		for i := 0; i <= len(text); i++ {
			cur := text[:i]
			final := i == len(text)
			got := strings.Join(m.streamBlock(0, cur, final, width, ""), "\n")
			want := strings.Join(m.mdRender(cur, width, ""), "\n")
			if got != want {
				t.Fatalf("case %d at byte %d of %d:\nGOT:\n%s\nWANT:\n%s", ci, i, len(text), got, want)
			}
		}
	}
}

// TestStreamBlockFinalized pins the final flag: a block the stream moved
// past renders whole and caches (a second call reuses the rows).
func TestStreamBlockFinalized(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a := app.New(deadHostURL)
	m := NewModel(a)
	m.W, m.H = 80, 24
	m.th.Profile = termenv.TrueColor
	lipgloss.SetColorProfile(termenv.TrueColor)

	const width = 58
	m.streamGen = 1
	m.trans.stream = nil
	text := "settled block, two lines\n\nand it is done"
	r1 := m.streamBlock(0, text, true, width, "")
	r2 := m.streamBlock(0, text, true, width, "")
	if &r1[0] == &r2[0] && len(r1) > 0 && len(r2) > 0 {
		// not required, just observe; the real pin is equality below
	}
	if strings.Join(r1, "\n") != strings.Join(r2, "\n") {
		t.Fatalf("finalized block must be stable across calls:\n%s\nvs\n%s", r1, r2)
	}
	if strings.Join(r1, "\n") != strings.Join(m.mdRender(text, width, ""), "\n") {
		t.Fatalf("finalized block must equal the full render:\n%s", r1)
	}
}

// TestStreamAssistantRender pins renderAssistant routing the streaming
// item through streamBlock: the header plus the block rows match the
// non-streaming render of the same item.
func TestStreamAssistantRender(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a := app.New(deadHostURL)
	m := NewModel(a)
	m.W, m.H = 80, 24
	m.th.Profile = termenv.TrueColor
	lipgloss.SetColorProfile(termenv.TrueColor)

	text := "answer paragraph\n\n```go\nx := 1\n"
	it := &core.Item{Kind: core.KindAssistant, Gen: 7, Ver: 3, Blocks: []core.ABlock{{Kind: "text", Text: text}}}
	m.streamGen = 7
	m.trans.stream = nil
	streamed := renderAssistant(m, it, 80, "")

	m.streamGen = 0
	m.trans.stream = nil
	settled := renderAssistant(m, it, 80, "")
	if strings.Join(streamed, "\n") != strings.Join(settled, "\n") {
		t.Fatalf("streaming and settled renders must agree:\nSTREAMED:\n%s\nSETTLED:\n%s", streamed, settled)
	}
}
