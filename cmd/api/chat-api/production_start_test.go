//go:build production_integration

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestChatAPIProductionStartup(t *testing.T) {
	if os.Getenv("RUN_CHAT_API_PRODUCTION_TEST") != "1" {
		t.Skip("set RUN_CHAT_API_PRODUCTION_TEST=1 to start the real chat-api process")
	}

	configDir := os.Getenv("CHAT_API_CONFIG_DIR")
	if configDir == "" {
		configDir = findConfigDir(t)
	}
	index := os.Getenv("CHAT_API_INDEX")
	if index == "" {
		index = "0"
	}
	startupWait := durationFromEnv(t, "CHAT_API_STARTUP_WAIT", 8*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", "run", ".", "-c", configDir, "-i", index)
	cmd.Dir = packageDir(t)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer stopProcessGroup(cmd.Process.Pid)

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err := <-done:
		t.Fatalf("chat-api exited before %s: %v\nstdout:\n%s\nstderr:\n%s", startupWait, err, stdout.String(), stderr.String())
	case <-time.After(startupWait):
		// The child process is still alive, so the production main/command path was executed.
	}

	stopProcessGroup(cmd.Process.Pid)

	select {
	case err := <-done:
		if err != nil {
			t.Logf("chat-api stopped after signal: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("chat-api did not stop within 5s\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
}

func packageDir(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func findConfigDir(t *testing.T) string {
	t.Helper()

	dir := packageDir(t)
	for {
		candidate := filepath.Join(dir, "config")
		if _, err := os.Stat(filepath.Join(candidate, "chat-api-chat.yml")); err == nil {
			return candidate
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("cannot find chat config directory; set CHAT_API_CONFIG_DIR")
		}
		dir = parent
	}
}

func durationFromEnv(t *testing.T, key string, fallback time.Duration) time.Duration {
	t.Helper()

	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	duration, err := time.ParseDuration(value)
	if err == nil {
		return duration
	}
	seconds, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("invalid %s=%q, use duration like 10s or integer seconds", key, value)
	}
	return time.Duration(seconds) * time.Second
}

func stopProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.Sleep(300 * time.Millisecond)
	if err := syscall.Kill(-pid, 0); err == nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}
