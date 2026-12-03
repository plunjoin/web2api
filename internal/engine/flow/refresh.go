package flow

import (
	"context"
	"errors"
	"time"

	"web2api/internal/config"
)

// StartAutoRefresh 启动空闲 Cookie 续期循环，由服务启动路径调用。
//
// 循环会刷新所有已启用账号（不只是第一条），复用项目页引导和
// persistRefreshedCookies：页面仍显示登录邮箱才写回，Cookie 无变化则跳过，
// 且不会用过期快照覆盖库里更新的凭据。失败只记账号状态，不走「立即检查」，
// 也不让账号进入冷却。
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
	accounts := append([]*flowAccount(nil), e.accounts...)
	e.mu.RUnlock()
	for _, account := range accounts {
		if ctx.Err() != nil {
			return
		}
		account.mu.Lock()
		enabled := account.enabled
		account.mu.Unlock()
		if !enabled {
			continue
		}
		tickCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		e.refreshAccountSession(tickCtx, account)
		cancel()
	}
}

// refreshAccountSession 访问项目页并把仍然有效的轮换 Cookie 写回。
// 失败只记录状态，不调用 CheckAccount，不加冷却。
func (e *Engine) refreshAccountSession(ctx context.Context, account *flowAccount) {
	account.mu.Lock()
	before := append([]Cookie(nil), account.cookies...)
	storedCookies := account.creds.Cookies
	projectID := account.projectID
	account.mu.Unlock()

	boot, err := e.bootstrapAccount(ctx, account, projectID, before)
	if err != nil {
		e.recordRefreshFailure(account, err)
		return
	}
	if err := e.persistRefreshedCookies(account, before, storedCookies, boot); err != nil {
		e.recordRefreshFailure(account, err)
		return
	}
	account.mu.Lock()
	account.lastErr = ""
	account.mu.Unlock()
	if boot.ProjectID != "" {
		e.setAccountProjectID(account, boot.ProjectID)
	}
}

func (e *Engine) bootstrapAccount(ctx context.Context, account *flowAccount, projectID string, cookies []Cookie) (Bootstrap, error) {
	if e.bootstrapFn != nil {
		return e.bootstrapFn(ctx, account, projectID, cookies)
	}
	if account == nil || account.client == nil {
		return Bootstrap{}, errors.New("账号没有可用的 Flow 客户端")
	}
	return account.client.Bootstrap(ctx, projectID, cookies)
}

func (e *Engine) recordRefreshFailure(account *flowAccount, err error) {
	if account == nil || err == nil {
		return
	}
	account.mu.Lock()
	account.lastErr = "登录态刷新失败: " + err.Error()
	account.mu.Unlock()
}
