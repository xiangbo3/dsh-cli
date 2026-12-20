// Built with AI-assisted development (DeepSeek Harness)
// Copyright (C) 2026 xiangbo3

package webhost

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"
)

// dyingFake is the fake dsh that prints its launch token and exits after
// secs seconds: the mid-run death selfHeal must relaunch.
func dyingFake(t *testing.T, port, secs int) string {
	t.Helper()
	requirePython(t)
	code := "import sys, http.server, socketserver, threading, time\n" +
		"a = sys.argv\n" +
		"port = int(a[a.index(\"--port\") + 1])\n" +
		"print(\"dsh web: http://127.0.0.1:%d/?token=HEAL-TOK-1\" % port, flush=True)\n" +
		"class H(http.server.BaseHTTPRequestHandler):\n" +
		"    def _ok(self):\n" +
		"        self.send_response(200)\n" +
		"        self.send_header(\"Content-Length\", \"2\")\n" +
		"        self.send_header(\"Connection\", \"close\")\n" +
		"        self.end_headers()\n" +
		"        self.wfile.write(b\"ok\")\n" +
		"    do_GET = do_POST = _ok\n" +
		"    def log_message(self, *a):\n" +
		"        pass\n" +
		"socketserver.ThreadingTCPServer.allow_reuse_address = True\n" +
		"srv = socketserver.ThreadingTCPServer((\"127.0.0.1\", port), H)\n" +
		"threading.Thread(target=srv.serve_forever, daemon=True).start()\n" +
		fmt.Sprintf("time.sleep(%d)\n", secs)
	script := "#!/bin/sh\nexec python3 -c '" + code + "' \"$@\"\n"
	p := filepath.Join(t.TempDir(), "dsh-fake.sh")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestSelfHeal pins the S0-1 relaunch: the child dies mid-run and a fresh
// launch of the same base takes over (a new pid, the port serving again).
func TestSelfHeal(t *testing.T) {
	port := freePort(t)
	t.Setenv("DSH_BIN", dyingFake(t, port, 4))
	t.Setenv("DSH_CLI_HOME", t.TempDir())

	h1, tok, err := Connect(downBase(port), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if h1 == nil || tok != "HEAL-TOK-1" {
		t.Fatalf("first launch = (%v, %q), want the fake token", h1, tok)
	}
	p1 := h1.Pid()
	if p1 == 0 {
		t.Fatal("no pid")
	}
	// The fake exits after 4s; the relaunch must settle within the
	// window (token + ready on the fresh child).
	deadline := time.Now().Add(30 * time.Second)
	for {
		if time.Now().After(deadline) {
			StopAll()
			t.Fatal("no relaunch within 30s")
		}
		if h := Current(); h != nil && h != h1 {
			if h.Pid() == p1 {
				t.Fatalf("relaunch reused the dead child's pid %d", p1)
			}
			waitPort(t, port) // the fresh child serves
			StopAll()
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// TestHealAllowed pins the crash-loop window: healMax heals fit, the next
// refuses, and stamps older than the window fall out.
func TestHealAllowed(t *testing.T) {
	healMu.Lock()
	healTimes = nil
	healMu.Unlock()
	for i := 0; i < healMax; i++ {
		if !healAllowed() {
			t.Fatalf("heal %d refused inside an empty window", i)
		}
	}
	if healAllowed() {
		t.Fatal("the crash-loop limit must refuse the next heal")
	}
	healMu.Lock()
	healTimes = []time.Time{time.Now().Add(-2 * time.Minute)}
	healMu.Unlock()
	if !healAllowed() {
		t.Fatal("stamps older than the window must fall out")
	}
	healMu.Lock()
	healTimes = nil
	healMu.Unlock()
}

// liveDshFake starts a listener on port whose command line matches
// killWeb's pkill fallback ("dsh web … --port PORT"): the args after the
// code ride the same line, so the kill path finds the process without
// lsof.
func liveDshFake(t *testing.T, port int) *exec.Cmd {
	t.Helper()
	requirePython(t)
	code := "import sys, http.server, socketserver\n" +
		"port = int(sys.argv[sys.argv.index(\"--port\") + 1])\n" +
		"class H(http.server.BaseHTTPRequestHandler):\n" +
		"    def _ok(self):\n" +
		"        self.send_response(200)\n" +
		"        self.send_header(\"Content-Length\", \"2\")\n" +
		"        self.send_header(\"Connection\", \"close\")\n" +
		"        self.end_headers()\n" +
		"        self.wfile.write(b\"ok\")\n" +
		"    do_GET = do_POST = _ok\n" +
		"    def log_message(self, *a):\n" +
		"        pass\n" +
		"socketserver.ThreadingTCPServer.allow_reuse_address = True\n" +
		"socketserver.ThreadingTCPServer((\"127.0.0.1\", port), H).serve_forever()\n"
	cmd := exec.Command("python3", "-c", code, "dsh", "web", "--port", strconv.Itoa(port))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// TestStop pins the --stop-web paths: non-loopback errors, a quiet port
// reports (false, nil), a live listener is killed and the port frees.
func TestStop(t *testing.T) {
	if _, err := exec.LookPath("lsof"); err != nil {
		// The kill sub-path needs either lsof or a pkill match; the
		// fake's command line covers the pkill fallback, but without
		// either tool the report is unverifiable.
		if _, perr := exec.LookPath("pkill"); perr != nil {
			t.Skip("neither lsof nor pkill available")
		}
	}
	t.Run("non-loopback", func(t *testing.T) {
		if _, err := Stop("http://10.9.8.7:4000"); err == nil {
			t.Fatal("want an error for a non-loopback base")
		}
	})
	t.Run("quiet port", func(t *testing.T) {
		stopped, err := Stop(downBase(freePort(t)))
		if stopped || err != nil {
			t.Fatalf("quiet port = (%v, %v), want (false, nil)", stopped, err)
		}
	})
	t.Run("live listener", func(t *testing.T) {
		port := freePort(t)
		liveDshFake(t, port)
		waitPort(t, port)
		stopped, err := Stop(downBase(port))
		if err != nil {
			t.Fatalf("Stop = %v", err)
		}
		if !stopped {
			t.Fatal("want stopped=true for a live listener")
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			c, err := net.DialTimeout("tcp", mustParse(downBase(port)).Host, 200*time.Millisecond)
			if err != nil {
				return // the port is free: the fake is dead, not the test
			}
			_ = c.Close()
			if time.Now().After(deadline) {
				t.Fatal("port still bound after Stop")
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
}

// TestRotateLogs pins the log cap: the newest logKeep survive, older ones
// go, and anything not a webhost log is untouched.
func TestRotateLogs(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < logKeep+2; i++ {
		n := fmt.Sprintf("webhost-8080-%d.log", i)
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(filepath.Join(dir, n), mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"config.json", "webhost-8080-9.txt"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rotateLogs(dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	sort.Strings(got)
	// The newest logKeep logs (i = logKeep-1 .. logKeep+1) survive; the
	// older webhost logs are dropped; the non-log files stay.
	var want []string
	for i := logKeep - 1; i <= logKeep+1; i++ {
		want = append(want, fmt.Sprintf("webhost-8080-%d.log", i))
	}
	want = append(want, "config.json", "webhost-8080-9.txt")
	sort.Strings(want)
	if len(got) != len(want) || len(want) != logKeep+2 {
		t.Fatalf("kept %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("kept %v, want %v", got, want)
		}
	}
}

// TestPace pins the probe backoff: the interval doubles to the cap and a
// reset restarts at the base.
func TestPace(t *testing.T) {
	p := pace{base: 100 * time.Millisecond, max: 800 * time.Millisecond}
	var got []time.Duration
	for i := 0; i < 5; i++ {
		got = append(got, p.next())
	}
	var want []time.Duration
	for _, d := range []time.Duration{100, 200, 400, 800, 800} {
		want = append(want, d*time.Millisecond)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pace = %v, want %v", got, want)
		}
	}
	p.reset()
	if d := p.next(); d != 100*time.Millisecond {
		t.Fatalf("after reset = %s, want the base", d)
	}
}
