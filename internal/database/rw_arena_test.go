package database

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

const (
	testCoreA = "0123456789abcdef0123456789abcdef"
	testCoreB = "abcdef0123456789abcdef0123456789"
)

func TestRWArenaBindingDecisionClaimsDurablyAndIsIdempotent(t *testing.T) {
	store := migratedTestStore(t)
	attempt, launch := testRWArenaOpaque(1), testRWArenaOpaque(2)
	if err := store.CreateProxyBinding("rw-uuid", "Old Name"); err != nil {
		t.Fatal(err)
	}
	if err := store.SubmitRWArenaBinding(attempt, testCoreA, launch, "deployment-a", "rw-uuid", "Player"); err != nil {
		t.Fatalf("submit pending association: %v", err)
	}
	var pending RWArenaPendingBinding
	if err := store.db.Where("attempt_id = ?", attempt).Take(&pending).Error; err != nil {
		t.Fatal(err)
	}
	originalExpiry := pending.ExpiresAt
	if err := store.SubmitRWArenaBinding(attempt, testCoreA, launch, "deployment-a", "rw-uuid", "Player"); err != nil {
		t.Fatalf("identical pending retry: %v", err)
	}
	if err := store.db.Where("attempt_id = ?", attempt).Take(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if !pending.ExpiresAt.Equal(originalExpiry) {
		t.Fatal("idempotent retry extended the consent deadline")
	}

	state, err := store.ApplyRWArenaBindingDecision(attempt, testCoreA, "confirm")
	if err != nil || state != "confirmed" {
		t.Fatalf("confirm = (%q, %v)", state, err)
	}
	binding, err := store.GetBindingByGameUUID("rw-uuid")
	if err != nil || binding == nil || binding.CBH != 1 || binding.HAUserUUID != testCoreA ||
		binding.PlayerName != "Player" || binding.QuickAuth {
		t.Fatalf("durable binding = (%+v, %v)", binding, err)
	}
	state, err = store.ApplyRWArenaBindingDecision(attempt, testCoreA, "confirm")
	if err != nil || state != "confirmed" {
		t.Fatalf("repeat confirm = (%q, %v)", state, err)
	}
	if _, err := store.ApplyRWArenaBindingDecision(attempt, testCoreA, "cancel"); !errors.Is(err, ErrRWArenaBindingConflict) {
		t.Fatalf("reverse decision error = %v", err)
	}
}

func TestRWArenaBindingDecisionRejectsForeignOwnerAndKeepsWinner(t *testing.T) {
	store := migratedTestStore(t)
	first, second := testRWArenaOpaque(3), testRWArenaOpaque(4)
	if err := store.SubmitRWArenaBinding(first, testCoreA, testRWArenaOpaque(5), "deployment-a", "shared-rw-uuid", "First"); err != nil {
		t.Fatal(err)
	}
	if err := store.SubmitRWArenaBinding(second, testCoreB, testRWArenaOpaque(6), "deployment-a", "shared-rw-uuid", "Second"); err != nil {
		t.Fatal(err)
	}
	if state, err := store.ApplyRWArenaBindingDecision(first, testCoreA, "confirm"); err != nil || state != "confirmed" {
		t.Fatalf("first confirmation = (%q, %v)", state, err)
	}
	if _, err := store.ApplyRWArenaBindingDecision(second, testCoreB, "confirm"); !errors.Is(err, ErrRWArenaBindingConflict) {
		t.Fatalf("competing confirmation error = %v", err)
	}
	binding, err := store.GetBindingByGameUUID("shared-rw-uuid")
	if err != nil || binding == nil || binding.HAUserUUID != testCoreA {
		t.Fatalf("winner was overwritten: (%+v, %v)", binding, err)
	}
}

func TestRWArenaBindingCancellationExpiryAndConflicts(t *testing.T) {
	store := migratedTestStore(t)
	cancelAttempt := testRWArenaOpaque(7)
	if err := store.SubmitRWArenaBinding(cancelAttempt, testCoreA, testRWArenaOpaque(8), "deployment-a", "cancelled-uuid", "Player"); err != nil {
		t.Fatal(err)
	}
	if state, err := store.ApplyRWArenaBindingDecision(cancelAttempt, testCoreA, "cancel"); err != nil || state != "cancelled" {
		t.Fatalf("cancel = (%q, %v)", state, err)
	}
	if binding, err := store.GetBindingByGameUUID("cancelled-uuid"); err != nil || binding != nil {
		t.Fatalf("cancel persisted an owner: (%+v, %v)", binding, err)
	}

	expiredAttempt := testRWArenaOpaque(9)
	if err := store.SubmitRWArenaBinding(expiredAttempt, testCoreA, testRWArenaOpaque(10), "deployment-a", "expired-uuid", "Player"); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Model(&RWArenaPendingBinding{}).Where("attempt_id = ?", expiredAttempt).
		Update("expires_at", time.Now().UTC().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	if state, err := store.ApplyRWArenaBindingDecision(expiredAttempt, testCoreA, "confirm"); err != nil || state != "expired" {
		t.Fatalf("expired confirm = (%q, %v)", state, err)
	}

	conflictAttempt := testRWArenaOpaque(11)
	if err := store.SubmitRWArenaBinding(conflictAttempt, testCoreA, testRWArenaOpaque(12), "deployment-a", "conflict-uuid", "Player"); err != nil {
		t.Fatal(err)
	}
	if err := store.SubmitRWArenaBinding(conflictAttempt, testCoreA, testRWArenaOpaque(12), "deployment-a", "other-uuid", "Player"); !errors.Is(err, ErrRWArenaBindingConflict) {
		t.Fatalf("changed retry error = %v", err)
	}
	if _, err := store.ApplyRWArenaBindingDecision(testRWArenaOpaque(13), testCoreA, "confirm"); !errors.Is(err, ErrRWArenaBindingUnknown) {
		t.Fatalf("unknown decision error = %v", err)
	}
}

func TestRWArenaConcurrentSameOwnerDecisionsConverge(t *testing.T) {
	store := migratedTestStore(t)
	if sqlDB, err := store.db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	attempts := []string{testRWArenaOpaque(14), testRWArenaOpaque(15)}
	for _, attempt := range attempts {
		if err := store.SubmitRWArenaBinding(attempt, testCoreA, testRWArenaOpaque(16), "deployment-a", "same-owner-uuid", "Player"); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(attempts))
	for _, attempt := range attempts {
		wg.Add(1)
		go func(attempt string) {
			defer wg.Done()
			state, err := store.ApplyRWArenaBindingDecision(attempt, testCoreA, "confirm")
			if err == nil && state != "confirmed" {
				err = fmt.Errorf("state = %s", state)
			}
			errs <- err
		}(attempt)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil && !errors.Is(err, ErrRWArenaBindingConflict) {
			t.Errorf("decision failed unexpectedly: %v", err)
		}
	}
	binding, err := store.GetBindingByGameUUID("same-owner-uuid")
	if err != nil || binding == nil || binding.HAUserUUID != testCoreA || binding.CBH != 1 {
		t.Fatalf("same-owner confirmations did not converge: (%+v, %v)", binding, err)
	}
}

func testRWArenaOpaque(fill byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = fill
	}
	return encodeTestBase64URL(raw)
}

func encodeTestBase64URL(value []byte) string {
	const encoding = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var encoded []byte
	for len(value) >= 3 {
		chunk := uint(value[0])<<16 | uint(value[1])<<8 | uint(value[2])
		encoded = append(encoded, encoding[(chunk>>18)&63], encoding[(chunk>>12)&63], encoding[(chunk>>6)&63], encoding[chunk&63])
		value = value[3:]
	}
	if len(value) == 2 {
		chunk := uint(value[0])<<16 | uint(value[1])<<8
		encoded = append(encoded, encoding[(chunk>>18)&63], encoding[(chunk>>12)&63], encoding[(chunk>>6)&63])
	} else if len(value) == 1 {
		chunk := uint(value[0]) << 16
		encoded = append(encoded, encoding[(chunk>>18)&63], encoding[(chunk>>12)&63])
	}
	return string(encoded)
}
