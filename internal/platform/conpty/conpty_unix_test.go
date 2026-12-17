//go:build !windows

package conpty

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
)

// pty.StartWithSize only calls exec.Cmd.Start(); a matching Wait is required or
// every closed terminal session leaves a [bash] <defunct> child under the
// long-lived panel process. These tests verify the shell is reaped on Close.
func TestUnixConsoleCloseReapsShell(t *testing.T) {
	shell := defaultShell()
	c, err := start(context.Background(), shell, shellEnv(shell), 80, 24)
	if err != nil {
		t.Fatalf("start pty shell: %v", err)
	}
	uc := c.(*unixConsole)
	pid := uc.cmd.Process.Pid

	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-uc.waitDone:
	default:
		t.Fatal("shell was not reaped when Close returned")
	}
	if uc.cmd.ProcessState == nil {
		t.Fatal("cmd.ProcessState is nil: Wait was never called")
	}
	assertNotZombie(t, pid)
}

// Repeated terminal sessions must not accumulate zombies.
func TestUnixConsoleRepeatedCloseNoZombies(t *testing.T) {
	shell := defaultShell()
	for i := 0; i < 3; i++ {
		c, err := start(context.Background(), shell, shellEnv(shell), 80, 24)
		if err != nil {
			t.Fatalf("round %d start: %v", i, err)
		}
		uc := c.(*unixConsole)
		pid := uc.cmd.Process.Pid
		if err := c.Close(); err != nil {
			t.Fatalf("round %d close: %v", i, err)
		}
		if uc.cmd.ProcessState == nil {
			t.Fatalf("round %d: Wait was never called", i)
		}
		if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); err == nil {
			t.Fatalf("round %d: shell %d still has a /proc entry (not reaped)", i, pid)
		}
		assertNotZombie(t, pid)
	}
}

// assertNotZombie inspects /proc/<pid>/stat on Linux. On non-Linux unixes
// /proc is absent, so the check is skipped.
func assertNotZombie(t *testing.T, pid int) {
	t.Helper()
	state, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return
	}
	idx := strings.LastIndex(string(state), ")")
	if idx < 0 || idx+1 >= len(state) {
		return
	}
	if fields := strings.Fields(string(state[idx+1:])); len(fields) > 0 && fields[0] == "Z" {
		t.Fatalf("shell %d is still a zombie after Close", pid)
	}
}
