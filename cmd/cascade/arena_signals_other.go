//go:build !linux && !darwin

package main

import "context"

func listenArenaRollbackSignals(context.Context, any) func() { return func() {} }
