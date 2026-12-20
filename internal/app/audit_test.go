// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package app

import (
	"testing"

	"dsh-cli/internal/config"
)

// TestStoredTokenIssuerBinding pins the launch-token gate: a stored
// token belongs to the base that printed it (CookieFor's rule, mirrored;
// audit X-9cdc0e4e94 — repointing the URL shipped the old host's
// whole-account credential into the new host's exchange query).
func TestStoredTokenIssuerBinding(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		base string
		want string
	}{
		{"empty", config.Config{}, "http://b", ""},
		{"legacy unbound accepted", config.Config{Token: "T"}, "http://b", "T"},
		{"same base", config.Config{Token: "T", TokenFor: "http://b"}, "http://b", "T"},
		{"same base trailing slash", config.Config{Token: "T", TokenFor: "http://b/"}, "http://b", "T"},
		{"foreign base withheld", config.Config{Token: "T", TokenFor: "http://a"}, "http://b", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StoredToken(&tc.cfg, tc.base); got != tc.want {
				t.Fatalf("StoredToken = %q, want %q", got, tc.want)
			}
		})
	}
}
