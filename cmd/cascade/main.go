package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"cascade"
	"cascade/internal/app"
	"cascade/internal/config"
)

func main() {
	logger := log.New(os.Stdout, "[cascade] ", log.LstdFlags|log.Lmicroseconds)
	cfg, err := config.Load()
	if err != nil {
		logger.Fatalf("configuration setup failed: %v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	application := app.New(cfg, logger, cascade.SDKFS)
	defer listenArenaRollbackSignals(ctx, application)()
	if err := application.Run(ctx); err != nil {
		logger.Fatalf("server exited with error: %v", err)
	}
}
