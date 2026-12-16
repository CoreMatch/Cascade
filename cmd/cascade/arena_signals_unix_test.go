//go:build linux || darwin

package main

import (
	"os"
	"syscall"
	"testing"
	"time"
)

type rollbackSignalsProbe chan string

func (p rollbackSignalsProbe) WithdrawArenaLobby()   { p <- "withdraw" }
func (p rollbackSignalsProbe) StopArenaNegotiation() { p <- "stop" }

func TestArenaRollbackSignals(t *testing.T) {
	probe := make(rollbackSignalsProbe, 2)
	defer listenArenaRollbackSignals(t.Context(), probe)()
	process, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		signal syscall.Signal
		want   string
	}{{syscall.SIGUSR1, "withdraw"}, {syscall.SIGUSR2, "stop"}} {
		if err := process.Signal(step.signal); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-probe:
			if got != step.want {
				t.Fatalf("%s dispatched %q, want %q", step.signal, got, step.want)
			}
		case <-time.After(time.Second):
			t.Fatalf("no dispatch for %s", step.signal)
		}
	}
}
