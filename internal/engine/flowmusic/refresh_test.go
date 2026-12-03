package flowmusic

import (
	"context"
	"strings"
	"testing"
	"time"

	"web2api/internal/config"
)

func TestRefreshIntervalWiring(t *testing.T) {
	if got := (config.FlowMusicConfig{}).RefreshInterval(); got != 25*time.Minute {
		t.Fatalf("default interval = %s, want 25m", got)
	}
	if got := (config.FlowMusicConfig{RefreshSeconds: 1800}).RefreshInterval(); got != 30*time.Minute {
		t.Fatalf("custom interval = %s, want 30m", got)
	}
	e := New(config.FlowMusicConfig{}, nil)
	t.Cleanup(e.Close)
	if e.refresh != 25*time.Minute {
		t.Fatalf("engine.refresh = %s, want 25m", e.refresh)
	}
	custom := New(config.FlowMusicConfig{RefreshSeconds: 1200}, nil)
	t.Cleanup(custom.Close)
	if custom.refresh != 20*time.Minute {
		t.Fatalf("custom engine.refresh = %s, want 20m", custom.refresh)
	}
}

func TestIdleRefreshNoOpWhenTokenFresh(t *testing.T) {
	m, e, fs := readyEngine(t)
	t.Cleanup(e.Close)
	m.mu.Lock()
	before := m.refreshCalls
	m.mu.Unlock()
	writes := len(fs.writes)
	e.refreshIdleAccounts(context.Background())
	m.mu.Lock()
	after := m.refreshCalls
	m.mu.Unlock()
	if after != before {
		t.Fatalf("fresh token should not rotate, refreshCalls %d → %d", before, after)
	}
	if len(fs.writes) != writes {
		t.Fatalf("fresh token should not persist, writes %d → %d", writes, len(fs.writes))
	}
}

func TestIdleRefreshPersistsWhenTokenStale(t *testing.T) {
	m, e, fs := readyEngine(t)
	t.Cleanup(e.Close)
	acc := e.accounts[0]
	acc.mu.Lock()
	acc.expiresAt = time.Now().Add(-time.Minute)
	acc.mu.Unlock()
	e.refreshIdleAccounts(context.Background())
	if got := fs.last(); got.RefreshToken != "rt-rotated-2" || got.AccessToken != "at-2" {
		t.Fatalf("stale idle refresh should persist rotated session: %+v", got)
	}
	m.mu.Lock()
	calls := m.refreshCalls
	m.mu.Unlock()
	if calls != 2 {
		t.Fatalf("refreshCalls = %d, want 2", calls)
	}
}

func TestIdleRefreshAllEnabledAccounts(t *testing.T) {
	m := newMockFlow(t)
	m.mu.Lock()
	m.validRefresh["rt-a"] = true
	m.validRefresh["rt-b"] = true
	m.validRefresh["rt-c"] = true
	m.mu.Unlock()
	e, fs := newTestEngine(t, m)
	t.Cleanup(e.Close)
	addReadyID(t, e, "1", "one", Credentials{RefreshToken: "rt-a"})
	addReadyID(t, e, "2", "two", Credentials{RefreshToken: "rt-b"})
	addReadyID(t, e, "3", "three", Credentials{RefreshToken: "rt-c"})
	if err := e.SetEnabled("3", false); err != nil {
		t.Fatal(err)
	}
	for _, acc := range e.accounts {
		acc.mu.Lock()
		acc.expiresAt = time.Now().Add(-time.Minute)
		acc.mu.Unlock()
	}
	m.mu.Lock()
	before := m.refreshCalls
	m.mu.Unlock()
	e.refreshIdleAccounts(context.Background())
	m.mu.Lock()
	after := m.refreshCalls
	m.mu.Unlock()
	if after-before != 2 {
		t.Fatalf("enabled accounts refreshed = %d, want 2", after-before)
	}
	// 三次入池各一次首刷，再加上两个启用账号的空闲续期。
	if len(fs.writes) < 5 {
		t.Fatalf("expected persisted rotations for enabled accounts, writes=%d", len(fs.writes))
	}
}

func TestIdleRefreshFailureRecordsStatus(t *testing.T) {
	m := newMockFlow(t)
	e, _ := newTestEngine(t, m)
	t.Cleanup(e.Close)
	if err := e.AddAccount("1", "test", Credentials{
		RefreshToken: "rt-already-used",
		AccessToken:  "at-valid",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if !e.Ready() {
		t.Fatal("pre-expired access token should start ready")
	}
	e.accounts[0].mu.Lock()
	e.accounts[0].expiresAt = time.Now().Add(-time.Minute)
	e.accounts[0].mu.Unlock()
	e.refreshIdleAccounts(context.Background())
	st := e.AccountStates()
	if len(st) != 1 || st[0].Status != "error" {
		t.Fatalf("status = %+v, want error", st)
	}
	if strings.Contains(strings.ToLower(st[0].Detail), "eyj") || strings.Contains(st[0].Detail, "rt-") {
		t.Fatalf("status must not include tokens: %q", st[0].Detail)
	}
	if e.Ready() {
		t.Fatal("rejected refresh should leave the account not ready")
	}
}

func TestStartAutoRefreshTickerRefreshesStaleToken(t *testing.T) {
	m, e, fs := readyEngine(t)
	t.Cleanup(e.Close)
	acc := e.accounts[0]
	acc.mu.Lock()
	acc.expiresAt = time.Now().Add(-time.Minute)
	acc.mu.Unlock()
	e.startAutoRefresh(20 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fs.last().RefreshToken == "rt-rotated-2" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	m.mu.Lock()
	calls := m.refreshCalls
	m.mu.Unlock()
	t.Fatalf("ticker did not persist rotated session, refreshCalls=%d last=%+v", calls, fs.last())
}

func addReadyID(t *testing.T, e *Engine, id, label string, creds Credentials) {
	t.Helper()
	if err := e.AddAccount(id, label, creds); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, st := range e.AccountStates() {
			if st.ID == id && st.Ready {
				time.Sleep(20 * time.Millisecond)
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("账号 %s 未就绪: %+v", id, e.AccountStates())
}
