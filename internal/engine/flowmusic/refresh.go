package flowmusic

import (
	"context"
	"time"

	"web2api/internal/config"
)

// StartAutoRefresh 启动空闲会话续期循环，由服务启动路径调用。
//
// 对所有已启用账号调用既有的 ensureToken：access_token 仍充足时不会
// 额外轮换 refresh_token；需要续期时在单飞锁内刷新并写回，保持原有轮换语义。
// 失败只更新账号状态，不走管理台「立即检查」。
//
// 生产间隔最短为 1 分钟；未配置时默认 25 分钟。测试可调用 startAutoRefresh
// 传入更短间隔。
func (e *Engine) StartAutoRefresh() {
	interval := e.refresh
	if interval <= 0 {
		interval = time.Duration(config.DefaultFlowIdleRefreshSeconds) * time.Second
	}
	if interval < time.Duration(config.MinFlowIdleRefreshSeconds)*time.Second {
		interval = time.Duration(config.MinFlowIdleRefreshSeconds) * time.Second
	}
	e.startAutoRefresh(interval)
}

// StopAutoRefresh 停止空闲续期循环。
func (e *Engine) StopAutoRefresh() {
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	if e.refreshCancel != nil {
		e.refreshCancel()
		e.refreshCancel = nil
	}
}

func (e *Engine) startAutoRefresh(interval time.Duration) {
	if interval <= 0 {
		interval = time.Duration(config.DefaultFlowIdleRefreshSeconds) * time.Second
	}
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	if e.refreshCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.refreshCancel = cancel
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				e.refreshIdleAccounts(ctx)
			}
		}
	}()
}

// refreshIdleAccounts 对所有已启用账号做一次空闲续期。
func (e *Engine) refreshIdleAccounts(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	e.mu.RLock()
	accounts := append([]*account(nil), e.accounts...)
	e.mu.RUnlock()
	for _, acc := range accounts {
		if ctx.Err() != nil {
			return
		}
		acc.mu.Lock()
		enabled := acc.enabled
		removed := acc.removed.Load()
		acc.mu.Unlock()
		if !enabled || removed {
			continue
		}
		tickCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		_ = e.ensureToken(tickCtx, acc, "")
		cancel()
	}
}
