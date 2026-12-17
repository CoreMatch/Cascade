package database

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	testCoreA = "0123456789abcdef0123456789abcdef"
	testCoreB = "abcdef0123456789abcdef0123456789"
)

func TestRWArenaBindingDoesNotTracePrivateValues(t *testing.T) {
	store := migratedTestStore(t)
	var output bytes.Buffer
	store.db.Logger = gormlogger.New(log.New(&output, "", 0), gormlogger.Config{LogLevel: gormlogger.Info})

	attempt, launch := testRWArenaOpaque(1), testRWArenaOpaque(2)
	const gameID, name = "private-native-identity", "Private Display Name"
	if binding, err := store.GetRWArenaBinding(gameID); err != nil || binding != nil {
		t.Fatalf("missing binding lookup = (%v, %v)", binding != nil, err)
	}
	if err := store.SubmitRWArenaBinding(attempt, testCoreA, launch, "deployment-a", gameID, name); err != nil {
		t.Fatal(err)
	}
	if state, err := store.ApplyRWArenaBindingDecision(attempt, testCoreA, "confirm"); err != nil || state != "confirmed" {
		t.Fatalf("confirm = (%q, %v)", state, err)
	}
	if binding, err := store.GetRWArenaBinding(gameID); err != nil || binding == nil ||
		binding.HAUserUUID != testCoreA || binding.Lang != "en" {
		t.Fatal("binding lookup did not return the confirmed owner and locale")
	}
	// Make the terminal row eligible for purge without tracing the fixture.
	if err := store.db.Session(&gorm.Session{Logger: gormlogger.Discard}).
		Model(&RWArenaPendingBinding{}).Where("attempt_id = ?", attempt).
		Update("purge_at", time.Now().UTC().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	if count, err := store.PurgeRWArenaBindings(256); err != nil || count != 1 {
		t.Fatalf("purge = (%d, %v)", count, err)
	}
	for _, value := range []string{attempt, launch, testCoreA, gameID, name} {
		if strings.Contains(output.String(), value) {
			t.Fatal("RW binding SQL diagnostics included a private value")
		}
	}
	const stockID = "stock-diagnostic-control"
	if _, err := store.GetBindingByGameUUID(stockID); err != nil || !strings.Contains(output.String(), stockID) {
		t.Fatal("stock lookup tracing was not enabled")
	}
}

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

func TestRWArenaMySQLDurability(t *testing.T) {
	dsn := os.Getenv("CASCADE_RW_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set CASCADE_RW_TEST_MYSQL_DSN to a disposable MySQL database (parseTime=true)")
	}
	logger := log.New(io.Discard, "", 0)
	if err := RunMigrationsForDB("mysql", dsn, logger); err != nil {
		t.Fatalf("run versioned migrations: %v", err)
	}
	t.Run("existing guest", func(t *testing.T) {
		testRWArenaMySQLDurability(t, dsn, logger, true)
	})
	t.Run("new identity", func(t *testing.T) {
		testRWArenaMySQLDurability(t, dsn, logger, false)
	})
}

func testRWArenaMySQLDurability(t *testing.T, dsn string, logger *log.Logger, existingGuest bool) {
	t.Helper()
	cfg := DBConfig{Type: "mysql", DSN: dsn}
	open := func() *GORMStore {
		t.Helper()
		store, err := NewGORMStore(cfg, logger)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	randomID := func() string {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw[:])
	}
	first, second, launch, game := "A"+randomID()[1:], "A"+randomID()[1:], randomID(), randomID()
	func() {
		store := open()
		defer store.Close()
		if existingGuest {
			if err := store.CreateProxyBinding(game, "Guest"); err != nil {
				t.Fatal(err)
			}
		}
		for attempt, core := range map[string]string{first: testCoreA, second: testCoreB} {
			if err := store.SubmitRWArenaBinding(attempt, core, launch, "mysql-test", game, "Player"); err != nil {
				t.Fatal(err)
			}
		}
	}()
	store := open()
	defer store.Close()
	if _, err := store.ApplyRWArenaBindingDecision("a"+first[1:], testCoreA, "cancel"); !errors.Is(err, ErrRWArenaBindingUnknown) {
		t.Fatalf("case-variant attempt ID matched another pending decision: %v", err)
	}
	type outcome struct {
		attempt, core, state string
		err                  error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	for attempt, core := range map[string]string{first: testCoreA, second: testCoreB} {
		go func() {
			<-start
			state, err := store.ApplyRWArenaBindingDecision(attempt, core, "confirm")
			results <- outcome{attempt, core, state, err}
		}()
	}
	close(start)
	var winner outcome
	conflicts := 0
	for range 2 {
		result := <-results
		switch {
		case result.err == nil && result.state == "confirmed":
			winner = result
		case errors.Is(result.err, ErrRWArenaBindingConflict):
			conflicts++
		default:
			t.Fatalf("unexpected confirmation state %q: %v", result.state, result.err)
		}
	}
	if winner.core == "" || conflicts != 1 {
		t.Fatal("competing confirmations did not select exactly one owner")
	}
	fresh := open()
	defer fresh.Close()
	if state, err := fresh.ApplyRWArenaBindingDecision(winner.attempt, winner.core, "confirm"); state != "confirmed" || err != nil {
		t.Fatalf("durable confirmation replay = (%q, %v)", state, err)
	}
	if err := fresh.db.Model(&RWArenaPendingBinding{}).Where("attempt_id IN ?", []string{first, second}).
		Update("purge_at", time.Now().UTC().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	if deleted, err := fresh.PurgeRWArenaBindings(256); deleted != 2 || err != nil {
		t.Fatalf("purge pending records = (%d, %v)", deleted, err)
	}
	binding, err := fresh.GetBindingByGameUUID(game)
	if err != nil || binding == nil || binding.HAUserUUID != winner.core || binding.CBH != 1 || binding.QuickAuth {
		t.Fatalf("confirmed owner did not survive purge: (%+v, %v)", binding, err)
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
