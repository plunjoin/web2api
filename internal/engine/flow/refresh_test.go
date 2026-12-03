package flow

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"web2api/internal/config"
	"web2api/internal/store"
)

func testCookies(value string) []Cookie {
	return []Cookie{
		{Name: "OSID", Value: value, Domain: "flow.google.com", Path: "/"},
		{Name: "SID", Value: "account", Domain: "google.com", Path: "/"},
	}
}

func testCreds(t *testing.T, value, email string) Credentials {
	t.Helper()
	encoded, err := json.Marshal(testCookies(value))
	if err != nil {
		t.Fatal(err)
	}
	return Credentials{Cookies: string(encoded), Email: email}
}

func addFlowAccount(t *testing.T, st *store.Store, engine *Engine, label, value, email string) store.Account {
	t.Helper()
	creds := testCreds(t, value, email)
	account, err := st.CreateAccount("flow", label, mustJSON(t, creds), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.AddAccount(strconv.FormatInt(account.ID, 10), label, creds); err != nil {
		t.Fatal(err)
	}
	return account
}

func storedCookies(t *testing.T, st *store.Store, id int64) string {
	t.Helper()
	row, err := st.GetAccount(id)
	if err != nil {
		t.Fatal(err)
	}
	var creds Credentials
	if err := json.Unmarshal([]byte(row.Credentials), &creds); err != nil {
		t.Fatal(err)
	}
	return creds.Cookies
}

func TestRefreshIntervalWiring(t *testing.T) {
	if got := (config.FlowConfig{}).RefreshInterval(); got != 25*time.Minute {
		t.Fatalf("default interval = %s, want 25m", got)
	}
	if got := (config.FlowConfig{RefreshSeconds: 1800}).RefreshInterval(); got != 30*time.Minute {
		t.Fatalf("custom interval = %s, want 30m", got)
	}
	engine := New(config.FlowConfig{}, nil)
	t.Cleanup(func() { _ = engine.Close() })
	if engine.refresh != 25*time.Minute {
		t.Fatalf("engine.refresh = %s, want 25m", engine.refresh)
	}
	custom := New(config.FlowConfig{RefreshSeconds: 1200}, nil)
	t.Cleanup(func() { _ = custom.Close() })
	if custom.refresh != 20*time.Minute {
		t.Fatalf("custom engine.refresh = %s, want 20m", custom.refresh)
	}
}

func TestStartAutoRefreshClampsShortInterval(t *testing.T) {
	engine := New(config.FlowConfig{RefreshSeconds: 1}, nil)
	t.Cleanup(func() { _ = engine.Close() })
	var calls atomic.Int32
	engine.bootstrapFn = func(context.Context, *flowAccount, string, []Cookie) (Bootstrap, error) {
		calls.Add(1)
		return Bootstrap{}, errors.New("should not fire immediately")
	}
	if err := engine.AddAccount("1", "main", testCreds(t, "old", "a@example.com")); err != nil {
		t.Fatal(err)
	}
	engine.StartAutoRefresh()
	time.Sleep(80 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("StartAutoRefresh should clamp below 1m and not tick immediately, calls=%d", calls.Load())
	}
}

func TestRefreshIdlePersistsOnSuccessfulBootstrap(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "persist.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine := New(config.FlowConfig{}, st)
	t.Cleanup(func() { _ = engine.Close() })
	account := addFlowAccount(t, st, engine, "main", "old", "a@example.com")
	engine.bootstrapFn = func(_ context.Context, acc *flowAccount, _ string, before []Cookie) (Bootstrap, error) {
		return Bootstrap{Email: "a@example.com", Cookies: testCookies("new")}, nil
	}
	engine.refreshIdleAccounts(context.Background())
	got := storedCookies(t, st, account.ID)
	if !strings.Contains(got, `"value":"new"`) {
		t.Fatalf("stored cookies = %s, want refreshed value", got)
	}
	if engine.accounts[0].lastErr != "" {
		t.Fatalf("lastErr = %q, want empty after success", engine.accounts[0].lastErr)
	}
	if !engine.accounts[0].cooldownUntil.IsZero() {
		t.Fatal("successful refresh should not start a cooldown")
	}
}

func TestRefreshIdleNoWriteWhenBootstrapFails(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "fail.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine := New(config.FlowConfig{}, st)
	t.Cleanup(func() { _ = engine.Close() })
	account := addFlowAccount(t, st, engine, "main", "old", "a@example.com")
	engine.bootstrapFn = func(context.Context, *flowAccount, string, []Cookie) (Bootstrap, error) {
		return Bootstrap{}, &AuthenticationError{Detail: "redirected to login"}
	}
	engine.refreshIdleAccounts(context.Background())
	got := storedCookies(t, st, account.ID)
	if strings.Contains(got, `"value":"new"`) || !strings.Contains(got, `"value":"old"`) {
		t.Fatalf("failed bootstrap wrote cookies: %s", got)
	}
	if engine.accounts[0].lastErr == "" {
		t.Fatal("failure should be recorded on the account")
	}
	if strings.Contains(strings.ToLower(engine.accounts[0].lastErr), "a@example.com") {
		t.Fatalf("status must not include email: %q", engine.accounts[0].lastErr)
	}
	if !engine.accounts[0].cooldownUntil.IsZero() && time.Now().Before(engine.accounts[0].cooldownUntil) {
		t.Fatal("idle refresh failure must not start a cooldown")
	}
}

func TestRefreshIdleNoWriteWhenEmailMissing(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "no-email.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine := New(config.FlowConfig{}, st)
	t.Cleanup(func() { _ = engine.Close() })
	account := addFlowAccount(t, st, engine, "main", "old", "a@example.com")
	engine.bootstrapFn = func(context.Context, *flowAccount, string, []Cookie) (Bootstrap, error) {
		return Bootstrap{Email: "  ", Cookies: testCookies("new")}, nil
	}
	engine.refreshIdleAccounts(context.Background())
	got := storedCookies(t, st, account.ID)
	if strings.Contains(got, `"value":"new"`) {
		t.Fatalf("missing email still wrote cookies: %s", got)
	}
	if engine.accounts[0].lastErr == "" {
		t.Fatal("missing email should be recorded")
	}
}

func TestRefreshIdleDoesNotOverwriteNewerCredentials(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "newer.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine := New(config.FlowConfig{}, st)
	t.Cleanup(func() { _ = engine.Close() })
	account := addFlowAccount(t, st, engine, "main", "old", "a@example.com")
	engine.bootstrapFn = func(_ context.Context, _ *flowAccount, _ string, _ []Cookie) (Bootstrap, error) {
		newer := testCreds(t, "imported", "a@example.com")
		if err := st.UpdateAccountRawCredentials(account.ID, mustJSON(t, newer)); err != nil {
			t.Errorf("UpdateAccountRawCredentials: %v", err)
		}
		if err := engine.ReplaceCredentials(strconv.FormatInt(account.ID, 10), newer); err != nil {
			t.Errorf("ReplaceCredentials: %v", err)
		}
		return Bootstrap{Email: "a@example.com", Cookies: testCookies("stale")}, nil
	}
	engine.refreshIdleAccounts(context.Background())
	got := storedCookies(t, st, account.ID)
	if strings.Contains(got, "stale") {
		t.Fatalf("stale snapshot overwrote newer cookies: %s", got)
	}
	if !strings.Contains(got, `"value":"imported"`) {
		t.Fatalf("stored cookies = %s, want the imported snapshot", got)
	}
}

func TestRefreshIdleAllEnabledAccounts(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "multi.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	engine := New(config.FlowConfig{}, st)
	t.Cleanup(func() { _ = engine.Close() })
	first := addFlowAccount(t, st, engine, "first", "old-a", "a@example.com")
	second := addFlowAccount(t, st, engine, "second", "old-b", "b@example.com")
	third := addFlowAccount(t, st, engine, "third", "old-c", "c@example.com")
	if err := engine.SetEnabled(strconv.FormatInt(third.ID, 10), false); err != nil {
		t.Fatal(err)
	}
	var seen sync.Map
	engine.bootstrapFn = func(_ context.Context, acc *flowAccount, _ string, before []Cookie) (Bootstrap, error) {
		seen.Store(acc.id, acc.creds.Email)
		next := "new-a"
		if acc.creds.Email == "b@example.com" {
			next = "new-b"
		}
		if acc.creds.Email == "c@example.com" {
			next = "new-c"
		}
		return Bootstrap{Email: acc.creds.Email, Cookies: testCookies(next)}, nil
	}
	engine.refreshIdleAccounts(context.Background())
	if _, ok := seen.Load(strconv.FormatInt(third.ID, 10)); ok {
		t.Fatal("disabled account should not be refreshed")
	}
	if storedCookies(t, st, first.ID) == "" || !strings.Contains(storedCookies(t, st, first.ID), `"value":"new-a"`) {
		t.Fatalf("first cookies = %s", storedCookies(t, st, first.ID))
	}
	if !strings.Contains(storedCookies(t, st, second.ID), `"value":"new-b"`) {
		t.Fatalf("second cookies = %s", storedCookies(t, st, second.ID))
	}
	if strings.Contains(storedCookies(t, st, third.ID), `"value":"new-c"`) {
		t.Fatalf("disabled account was written: %s", storedCookies(t, st, third.ID))
	}
	if _, ok := seen.Load(strconv.FormatInt(first.ID, 10)); !ok {
		t.Fatal("first enabled account was skipped")
	}
	if _, ok := seen.Load(strconv.FormatInt(second.ID, 10)); !ok {
		t.Fatal("second enabled account was skipped")
	}
}

func TestStartAutoRefreshTickerFires(t *testing.T) {
	engine := New(config.FlowConfig{}, nil)
	t.Cleanup(func() { _ = engine.Close() })
	if err := engine.AddAccount("1", "main", testCreds(t, "old", "a@example.com")); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	engine.bootstrapFn = func(context.Context, *flowAccount, string, []Cookie) (Bootstrap, error) {
		calls.Add(1)
		return Bootstrap{Email: "a@example.com", Cookies: testCookies("old")}, nil
	}
	engine.startAutoRefresh(20 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls.Load() >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ticker did not fire, calls=%d", calls.Load())
}
