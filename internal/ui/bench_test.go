// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package ui

import (
	"testing"

	"dsh-cli/internal/app"
	"dsh-cli/internal/core"
)

func BenchmarkPlainWidth(b *testing.B) {
	s := "\x1b[31mhello\x1b[0m world \x1b[1m\x1b[32mbold\x1b[0m"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = plainWidth(s)
	}
}

func BenchmarkTransCacheApply(b *testing.B) {
	m := NewModel(app.New(deadHostURL))
	m.W, m.H = 80, 24
	m.st.SetActive("s1")
	items := []*core.Item{{Kind: core.KindUser, Text: "hello", Gen: 1, Ver: 1}}
	c := newTransCache()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		items[0].Ver++
		c.apply(m, items)
	}
}

func BenchmarkTransCacheApplyUnchanged(b *testing.B) {
	m := NewModel(app.New(deadHostURL))
	m.W, m.H = 80, 24
	m.st.SetActive("s1")
	items := []*core.Item{{Kind: core.KindUser, Text: "hello", Gen: 1, Ver: 1}}
	c := newTransCache()
	c.apply(m, items)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.apply(m, items)
	}
}
