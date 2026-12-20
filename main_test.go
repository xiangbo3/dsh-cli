// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package main

import (
	"reflect"
	"testing"
)

func TestReorderFlags(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"flags after prompt", []string{"Reply with exactly: OK. No other words.", "--timeout", "110s"}, []string{"--timeout", "110s", "Reply with exactly: OK. No other words."}},
		{"flags before prompt", []string{"-v", "hello"}, []string{"-v", "hello"}},
		{"bool flag then prompt", []string{"--new", "say hi"}, []string{"--new", "say hi"}},
		{"equated flag after prompt", []string{"go", "--timeout=5s"}, []string{"--timeout=5s", "go"}},
		{"no flags", []string{"status"}, []string{"status"}},
		{"mixed", []string{"--session", "abc", "prompt text", "-v"}, []string{"--session", "abc", "-v", "prompt text"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := reorderFlags(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("reorderFlags(%v) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestParseByteSize(t *testing.T) {
	for in, want := range map[string]int64{
		"1024":   1024,
		"1K":     1 << 10,
		"2KiB":   2 << 10,
		"256M":   256 << 20,
		"1G":     1 << 30,
		"512MiB": 512 << 20,
		" 64MB ": 64 << 20,
		"bad":    0,
	} {
		got, err := parseByteSize(in)
		if in == "bad" {
			if err == nil {
				t.Fatalf("parseByteSize(%q) = %d, want error", in, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Fatalf("parseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
}
