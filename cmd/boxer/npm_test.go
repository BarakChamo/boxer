package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A signal sent to the npm launcher alone, as `timeout` and process managers send it, reaches
// boxer, whose exit code the launcher then returns.
func TestTheNpmLauncherForwardsSignals(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	src, err := os.ReadFile("../../npm/bin/boxer.js")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	launcher, ready := filepath.Join(dir, "bin", "boxer.js"), filepath.Join(dir, "ready")
	// Held still from starting boxer until after the signal, the launcher must already be listening.
	start := "const child = spawn(binary, process.argv.slice(2), { stdio: 'inherit' });\n"
	js := strings.Replace(string(src), start, start+"while (!fs.existsSync('"+ready+"'));\nAtomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 300);\n", 1)
	if js == string(src) {
		t.Fatal("the launcher no longer starts boxer with the line this test looks for")
	}
	for path, body := range map[string]string{
		launcher:                              js,
		filepath.Join(dir, "vendor", "boxer"): "#!/bin/sh\ntrap 'echo stopped; exit 9' TERM\n: > '" + ready + "'\nwhile :; do sleep 0.05; done\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	cmd := exec.Command(node, launcher)
	cmd.Stdout = &out
	cmd.WaitDelay = 5 * time.Second // boxer left behind holds the pipe open
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("the launcher never started boxer")
		}
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	if cmd.ProcessState.ExitCode() != 9 || !strings.Contains(out.String(), "stopped") {
		t.Fatalf("exit %d, output %q", cmd.ProcessState.ExitCode(), out.String())
	}
}
