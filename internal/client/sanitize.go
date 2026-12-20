// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

// Terminal hygiene at the unary ingress (threat-model G1): every display
// string a host answer carries passes the control/ANSI strip here, so
// all consumers — the store mirror, the pickers, the popups and the
// one-shot prints — see screen-safe text. Ids ride too: control bytes are
// never a legal part of one, and a stripped id that came back from the
// host still matches the host's own echoes.
package client

import (
	"dsh-cli/internal/protocol"
	"dsh-cli/internal/textutil"
)

func stripHostDescription(h *protocol.HostDescription) {
	if h == nil {
		return
	}
	h.Version = textutil.StripTerminal(h.Version)
	h.Cwd = textutil.StripTerminal(h.Cwd)
	h.Provider = textutil.StripTerminal(h.Provider)
	h.Model = textutil.StripTerminal(h.Model)
	h.Home = textutil.StripTerminal(h.Home)
}

func stripSessionModels(m *protocol.SessionModels) {
	if m == nil {
		return
	}
	m.Current.Provider = textutil.StripTerminal(m.Current.Provider)
	m.Current.Model = textutil.StripTerminal(m.Current.Model)
	m.Current.ReasoningEffort = textutil.StripTerminal(m.Current.ReasoningEffort)
	for i := range m.Groups {
		g := &m.Groups[i]
		g.Id = textutil.StripTerminal(g.Id)
		g.Name = textutil.StripTerminal(g.Name)
		for j := range g.Models {
			mo := &g.Models[j]
			mo.Id = textutil.StripTerminal(mo.Id)
			mo.Name = textutil.StripTerminal(mo.Name)
			mo.Description = textutil.StripTerminal(mo.Description)
			if mo.Reasoning != nil {
				for k := range mo.Reasoning.Efforts {
					e := &mo.Reasoning.Efforts[k]
					e.Id = textutil.StripTerminal(e.Id)
					e.Name = textutil.StripTerminal(e.Name)
					e.Description = textutil.StripTerminal(e.Description)
				}
			}
		}
	}
	for i := range m.Failures {
		f := &m.Failures[i]
		f.Id = textutil.StripTerminal(f.Id)
		f.Name = textutil.StripTerminal(f.Name)
		f.Message = textutil.StripTerminal(f.Message)
	}
}

func stripSkillEntries(items []protocol.SkillEntry) {
	for i := range items {
		items[i].Name = textutil.StripTerminal(items[i].Name)
		items[i].Description = textutil.StripTerminal(items[i].Description)
		items[i].WhenToUse = textutil.StripTerminal(items[i].WhenToUse)
	}
}

func stripAgentPresets(resp *protocol.AgentPresetListResponse) {
	if resp == nil {
		return
	}
	for i := range resp.Presets {
		p := &resp.Presets[i]
		p.Id = textutil.StripTerminal(p.Id)
		p.Trust = textutil.StripTerminal(p.Trust)
		p.Name = textutil.StripTerminal(p.Name)
		p.Description = textutil.StripTerminal(p.Description)
		p.Broken = textutil.StripTerminal(p.Broken)
	}
}

func stripPermissionOptions(opts []protocol.PermissionOption) {
	for i := range opts {
		opts[i].Value = textutil.StripTerminal(opts[i].Value)
		opts[i].Name = textutil.StripTerminal(opts[i].Name)
		opts[i].Description = textutil.StripTerminal(opts[i].Description)
	}
}

func stripPermissionCatalog(c *protocol.PermissionCatalog) {
	if c == nil {
		return
	}
	stripPermissionOptions(c.Options)
	stripPermissionOptions(c.DefaultOptions)
}

func stripSearch(resp *protocol.SessionSearchResponse) {
	if resp == nil {
		return
	}
	for i := range resp.Items {
		it := &resp.Items[i]
		it.Snippet = textutil.StripTerminal(it.Snippet)
	}
}
