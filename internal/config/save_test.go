// Built with AI-assisted development (Deepseek Harness)
// Copyright (C) 2026 xiangbo3

package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"dsh-cli/internal/version"
)

// TestSaveConcurrent pins S1-2: the Save racing itself (the TUI's
// /language and /status write back while the boot path saves) must land
// one complete document — a winner's value, never a torn mix.
func TestSaveConcurrent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DSH_CLI_HOME", dir)
	const n = 16
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := Load()
			c.URL = fmt.Sprintf("http://127.0.0.1:%d", 3000+i)
			if err := Save(c); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	raw, err := os.ReadFile(filepath.Join(dir, File))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("torn file after %d concurrent saves: %s", n, raw)
	}
	u, _ := doc["url"].(string)
	ok := false
	for i := 0; i < n; i++ {
		if u == fmt.Sprintf("http://127.0.0.1:%d", 3000+i) {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("url = %q, want one of the %d written values", u, n)
	}
}

// TestSaveChmodLeftoverTmp pins that a leftover tmp from an older run
// (mode 0644) does not ride the rename: WriteFile keeps an existing
// file's mode, so Save chmods the tmp explicitly.
func TestSaveChmodLeftoverTmp(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DSH_CLI_HOME", dir)
	p := filepath.Join(dir, File)
	if err := os.WriteFile(p+".tmp."+fmt.Sprint(os.Getpid()), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Save(Config{URL: "http://127.0.0.1:3080"}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("saved file mode = %o, want 0600 (leftover tmp rode the rename)", perm)
	}
}

// TestLoadChmodOnDemand pins the S1-2 chmod: an already-0600 file is left
// untouched (no mtime churn), a world-readable one is fixed to owner-only.
func TestLoadChmodOnDemand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DSH_CLI_HOME", dir)
	p := filepath.Join(dir, File)
	// Stamped with the current version so Load's version gate does not
	// rewrite the file under the mtime assertion.
	if err := os.WriteFile(p, []byte(fmt.Sprintf(`{"_version": %q}%c`, version.Version, '\n')), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	Load()
	after, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if after.ModTime() != before.ModTime() {
		t.Fatalf("Load touched an already-0600 file (%s -> %s)", before.ModTime(), after.ModTime())
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	Load()
	after, err = os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := after.Mode().Perm(); perm != 0o600 {
		t.Fatalf("0644 file left %o, want 0600", perm)
	}
}
