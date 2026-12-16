//go:build linux || darwin

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

type arenaRollbackOperator interface {
	WithdrawArenaLobby()
	StopArenaNegotiation()
}

func listenArenaRollbackSignals(ctx context.Context, application arenaRollbackOperator) func() {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGUSR1, syscall.SIGUSR2)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case sig := <-signals:
				switch sig {
				case syscall.SIGUSR1:
					application.WithdrawArenaLobby()
				case syscall.SIGUSR2:
					application.StopArenaNegotiation()
				}
			}
		}
	}()
	return func() {
		signal.Stop(signals)
		cancel()
		<-done
	}
}
