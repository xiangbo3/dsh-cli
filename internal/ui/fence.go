// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

// Package ui fence.go: the panic fence around the bubbletea event and
// render paths. A panic in Update or View must not take the whole TUI
// down (the terminal would be left in alt-screen with the cursor hidden,
// the exact state main.go's defer recovers from only at program exit).
// Instead the panic is logged to stderr and the frame is dropped: Update
// returns no command (state changes the handler already applied stand —
// the fence cannot roll them back), View returns a blank frame, and the
// next message or tick redraws.
package ui

import (
	"fmt"
	"os"
	"runtime/debug"
	"sync/atomic"

	"github.com/charmbracelet/bubbletea"
)

// uiPanicLog bounds stderr noise: a panic that repeats every frame (a
// stuck render) must not flood the pipe. The first few carry the stack.
var uiPanicLog atomic.Int64

// uiPanicCap is how many panics log a full stack before silencing to a
// count (the process is already broken; the rest is noise).
const uiPanicCap = 5

// fence runs f, recovering any panic: it logs to stderr (stack on the
// first uiPanicCap) and swallows it so the TUI survives the frame.
func fence(where string, f func()) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		n := uiPanicLog.Add(1)
		if n <= uiPanicCap {
			fmt.Fprintf(os.Stderr, "dsh-cli %s recovered from panic: %v\n", where, r)
			debug.PrintStack()
		}
	}()
	f()
}

// Update is the tea model update: the update body under the panic fence.
// A panicking handler drops its command instead of killing the program
// (mutations applied before the panic stand).
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var out tea.Cmd
	fence("update", func() { _, out = m.update(msg) })
	return m, out
}

// View is the tea model render: the view body under the panic fence.
// A panicking frame renders blank for one tick and redraws on the next
// message, instead of crashing the program mid-frame.
func (m *Model) View() string {
	var out string
	fence("view", func() { out = m.view() })
	return out
}
