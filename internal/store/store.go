// Package store 提供号池管理平台的 SQLite 存储：
// accounts（各引擎账号）、api_keys（对外 Key 分发）、usage_log（用量明细）。
// 使用 modernc.org/sqlite（纯 Go，无 cgo）。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store SQLite 存储。
type Store struct {
	db *sql.DB
}

// Account 账号记录。engine 是供应商名：geminiweb（Gemini 网页号）、
// aistudio（AI Studio 号）、flow、custom，以及 codex / workbuddy 等订阅引擎。
type Account struct {
	ID          int64  `json:"id"`
	Engine      string `json:"engine"` // geminiweb | aistudio | flow | flowmusic | custom | codex | workbuddy 等
	Label       string `json:"label"`
	Credentials string `json:"-"` // JSON 字符串（凭据，不对外输出）
	Enabled     bool   `json:"enabled"`
	Status      string `json:"status"` // unknown | initializing | ok | error | disabled
	Detail      string `json:"detail"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// APIKey 对外分发的 Key。
type APIKey struct {
	ID        int64  `json:"id"`
	Key       string `json:"key"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	CreatedAt int64  `json:"created_at"`
	// CostLimit 是 Key 的金额额度（微元），0 表示不限。
	CostLimit int64 `json:"cost_limit"`
	// CostUsed 是已扣减金额（微元，= Σ 本次请求金额）。
	CostUsed int64 `json:"cost_used"`
	// Multiplier 是 Key 倍率（分组默认倍率），与模型倍率相乘，默认 1。
	Multiplier float64 `json:"multiplier"`
	// UserID 归属用户（0 = 无归属：config Key 或管理员直接创建的 Key）。
	UserID int64 `json:"user_id"`
	// CostRemaining 剩余额度（微元）；不限额时为 null。
	CostRemaining *int64 `json:"cost_remaining"`
	// QuotaExhausted 额度是否已用尽（用尽后请求返回 429 insufficient_quota）。
	QuotaExhausted bool `json:"quota_exhausted"`
	// ExpiresAt 过期时间（Unix 秒），0 表示永不过期；过期后请求返回 401 key_expired。
	ExpiresAt int64 `json:"expires_at"`
	// Expired 是否已过期（派生字段）。
	Expired bool `json:"expired"`
	// AllowedModels 模型白名单；空表示允许全部。支持末尾 * 前缀匹配（如 gemini-3.5-*）。
	AllowedModels []string `json:"allowed_models"`
	// RPMLimit 每分钟请求数上限，0 表示只受全局限流约束。
	RPMLimit int64 `json:"rpm_limit"`
}

// fillQuota 计算派生字段 CostRemaining / QuotaExhausted。
func (k *APIKey) fillQuota() {
	k.Expired = k.ExpiresAt > 0 && now() >= k.ExpiresAt
	if k.AllowedModels == nil {
		k.AllowedModels = []string{}
	}
	k.CostRemaining = nil
	k.QuotaExhausted = false
	if k.CostLimit > 0 {
		remaining := k.CostLimit - k.CostUsed
		if remaining < 0 {
			remaining = 0
		}
		k.CostRemaining = &remaining
		k.QuotaExhausted = k.CostUsed >= k.CostLimit
	}
}

// UsageRow 聚合用量行。
type UsageRow struct {
	APIKey           string `json:"api_key"`
	Engine           string `json:"engine"`
	Model            string `json:"model"`
	Requests         int64  `json:"requests"`
	SuccessRequests  int64  `json:"success_requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
}

// Open 打开/创建数据库并执行迁移。
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建数据目录失败: %w", err)
		}
	}
	// busy_timeout 避免并发写时的锁等待失败；WAL 提升读写并发
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)", filepath.ToSlash(path))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}
	db.SetMaxOpenConns(1) // modernc sqlite 单写者，避免 SQLITE_BUSY
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭。
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	// 历史版本的 accounts 表带 CHECK(engine IN ('a','b')) 约束，
	// 阻止 codex/workbuddy 等新引擎写入；检测到时重建为无约束版本。
	// 注意顺序：本迁移在 CREATE TABLE 之前执行，仅用于已存在的旧表；
	// 全新库直接由下方建表语句创建无约束版本。
	if err := s.migrateAccountsEngineCheck(); err != nil {
		return fmt.Errorf("迁移 accounts 表失败: %w", err)
	}
	statements := []string{
		`CREATE TABLE IF NOT EXISTS admin_settings (
			id INTEGER PRIMARY KEY CHECK(id=1),
			email TEXT NOT NULL,
			nickname TEXT NOT NULL,
			password_hash TEXT NOT NULL,
			redis_url TEXT NOT NULL,
			jwt_secret TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS accounts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			engine TEXT NOT NULL,
			label TEXT NOT NULL,
			credentials TEXT NOT NULL DEFAULT '{}',
			enabled INTEGER NOT NULL DEFAULT 1,
			status TEXT NOT NULL DEFAULT 'unknown',
			detail TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_accounts_engine_label ON accounts(engine, label)`,
		`CREATE TABLE IF NOT EXISTS cookie_sessions (
			account_id INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
			data BLOB NOT NULL, updated_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS gemini_upload_sessions (
			id TEXT PRIMARY KEY, url TEXT NOT NULL, expires_at INTEGER NOT NULL
		)`,
		`CREATE TRIGGER IF NOT EXISTS invalidate_cookie_session AFTER UPDATE OF credentials ON accounts
			WHEN NEW.credentials != OLD.credentials BEGIN DELETE FROM cookie_sessions WHERE account_id=NEW.id; END`,
		`CREATE TABLE IF NOT EXISTS api_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			key TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS usage_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			api_key TEXT NOT NULL,
			engine TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			requests INTEGER NOT NULL DEFAULT 1,
			success INTEGER NOT NULL DEFAULT 1,
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			ts INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_ts ON usage_log(ts)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_key ON usage_log(api_key, ts)`,
		// 模型倍率：model='*' 为未单独配置模型时的默认倍率。
		`CREATE TABLE IF NOT EXISTS model_multipliers (
			model TEXT PRIMARY KEY,
			multiplier REAL NOT NULL DEFAULT 1,
			updated_at INTEGER NOT NULL
		)`,
		// 路由组（供应商）倍率：作用于该组内未单独设置倍率的模型。
		// 键是引擎名（custom 代表全部第三方 Key），与用量记录的 engine 列同一口径。
		`CREATE TABLE IF NOT EXISTS group_multipliers (
			group_key TEXT PRIMARY KEY,
			multiplier REAL NOT NULL DEFAULT 1,
			updated_at INTEGER NOT NULL
		)`,
		// 模型单价（人民币元 / 百万 Token）；'*' 为默认单价。
		// cache_read_price = -1 表示未单独定价，缓存命中按输入价计费。
		`CREATE TABLE IF NOT EXISTS model_prices (
			model TEXT PRIMARY KEY,
			input_price REAL NOT NULL DEFAULT 1,
			output_price REAL NOT NULL DEFAULT 1,
			cache_read_price REAL NOT NULL DEFAULT -1,
			updated_at INTEGER NOT NULL
		)`,
		// 模型上下架与检查记录：无记录视为启用；enabled=0 时下游 /v1/models 不可见。
		`CREATE TABLE IF NOT EXISTS model_settings (
			model TEXT PRIMARY KEY,
			enabled INTEGER NOT NULL DEFAULT 1,
			updated_at INTEGER NOT NULL,
			last_check_at INTEGER NOT NULL DEFAULT 0,
			last_check_ok INTEGER NOT NULL DEFAULT 0,
			last_check_detail TEXT NOT NULL DEFAULT ''
		)`,
		// 逐请求用量明细（ts 为 Unix 秒）。estimated=1 表示 Token 数含本地估算。
		`CREATE TABLE IF NOT EXISTS usage_records (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ts INTEGER NOT NULL,
			key_id INTEGER NOT NULL DEFAULT 0,
			api_key TEXT NOT NULL DEFAULT '',
			engine TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			endpoint TEXT NOT NULL DEFAULT '',
			stream INTEGER NOT NULL DEFAULT 0,
			success INTEGER NOT NULL DEFAULT 1,
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			estimated INTEGER NOT NULL DEFAULT 0,
			model_multiplier REAL NOT NULL DEFAULT 1,
			key_multiplier REAL NOT NULL DEFAULT 1,
			multiplier REAL NOT NULL DEFAULT 1,
			cost_micros INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			error_kind TEXT NOT NULL DEFAULT '',
			attempts TEXT NOT NULL DEFAULT '',
			latency_ms INTEGER NOT NULL DEFAULT 0,
			client TEXT NOT NULL DEFAULT '',
			client_ip TEXT NOT NULL DEFAULT '',
			actual_model TEXT NOT NULL DEFAULT '',
			account_id INTEGER NOT NULL DEFAULT 0,
			account_label TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT '',
			status_code INTEGER NOT NULL DEFAULT 0,
			ttft_ms INTEGER NOT NULL DEFAULT 0,
			cached_tokens INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_records_ts ON usage_records(ts)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_records_key ON usage_records(key_id, ts)`,
		// 模型目录快照：「获取模型」从供应商拉到的列表按引擎整表替换后存在这里，
		// 管理台模型页下次打开直接读它，不再用引擎写死的默认目录。
		`CREATE TABLE IF NOT EXISTS model_catalog (
				engine TEXT NOT NULL,
				model TEXT NOT NULL,
				display_name TEXT NOT NULL DEFAULT '',
				kind TEXT NOT NULL DEFAULT '',
				free INTEGER NOT NULL DEFAULT 0,
				fetched_at INTEGER NOT NULL,
				PRIMARY KEY (engine, model)
			)`,
		// 视频长任务归属：提交时记下任务属于哪家供应商、哪个账号，
		// 轮询与下载按这张表精确回原来的引擎，不靠挨个引擎去试。
		`CREATE TABLE IF NOT EXISTS video_operations (
			operation_id TEXT PRIMARY KEY,
			engine TEXT NOT NULL DEFAULT '',
			account_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			file_id TEXT NOT NULL DEFAULT '',
			meta TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_video_operations_file ON video_operations(file_id)`,
	}
	statements = append(statements, platformSchema...)
	for _, stmt := range statements {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("迁移失败: %w", err)
		}
	}
	// 计费口径从「Token 积分」改为「微元」：旧列原地改名，历史数值无需换算
	// （旧的 1 计费 Token 恰好等于 1 微元）。
	if err := s.renameLegacyBillingColumns(); err != nil {
		return fmt.Errorf("迁移计费列失败: %w", err)
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO platform_settings (key, value)
		SELECT 'video_price_micros_per_second', value FROM platform_settings WHERE key = 'video_tokens_per_second'`); err != nil {
		return fmt.Errorf("迁移视频单价设置失败: %w", err)
	}
	if _, err := s.db.Exec(`DELETE FROM platform_settings WHERE key = 'video_tokens_per_second'`); err != nil {
		return fmt.Errorf("迁移视频单价设置失败: %w", err)
	}
	// 旧库补列（CREATE TABLE IF NOT EXISTS 不会给已有表加列）。
	for _, column := range []struct{ table, name, ddl string }{
		{"api_keys", "cost_limit", "INTEGER NOT NULL DEFAULT 0"},
		{"api_keys", "cost_used", "INTEGER NOT NULL DEFAULT 0"},
		{"api_keys", "multiplier", "REAL NOT NULL DEFAULT 1"},
		{"api_keys", "expires_at", "INTEGER NOT NULL DEFAULT 0"},
		{"api_keys", "allowed_models", "TEXT NOT NULL DEFAULT ''"},
		{"api_keys", "rpm_limit", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "latency_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"api_keys", "user_id", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "user_id", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "user_multiplier", "REAL NOT NULL DEFAULT 1"},
		{"usage_records", "refunded_micros", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "client", "TEXT NOT NULL DEFAULT ''"},
		{"usage_records", "actual_model", "TEXT NOT NULL DEFAULT ''"},
		{"usage_records", "account_id", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "account_label", "TEXT NOT NULL DEFAULT ''"},
		{"usage_records", "provider", "TEXT NOT NULL DEFAULT ''"},
		{"usage_records", "status_code", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "ttft_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "cached_tokens", "INTEGER NOT NULL DEFAULT 0"},
		{"usage_records", "client_ip", "TEXT NOT NULL DEFAULT ''"},
		{"usage_records", "error_kind", "TEXT NOT NULL DEFAULT ''"},
		{"usage_records", "attempts", "TEXT NOT NULL DEFAULT ''"},
		{"model_catalog", "free", "INTEGER NOT NULL DEFAULT 0"},
		// 管理员显式声明的模型用途。空串 = 未声明，按能力标记与关键词推断；
		// 非空时以这里的值为准，第三方供应商的模型名猜不出用途时靠它纠正。
		{"model_settings", "kind", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := s.ensureColumn(column.table, column.name, column.ddl); err != nil {
			return fmt.Errorf("迁移失败: %w", err)
		}
	}
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_api_keys_user ON api_keys(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_records_user ON usage_records(user_id, ts)`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("迁移失败: %w", err)
		}
	}
	return nil
}

// migrateAccountsEngineCheck 在旧库的 accounts 表仍带
// CHECK(engine IN ('a','b')) 约束时重建为无引擎约束版本（保留全部数据）。
func (s *Store) migrateAccountsEngineCheck() error {
	var ddl string
	err := s.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'accounts'`).Scan(&ddl)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // 表尚未创建（首次启动），交给后续 CREATE TABLE
		}
		return err
	}
	if !strings.Contains(strings.ToUpper(ddl), "CHECK") || !strings.Contains(strings.ToUpper(ddl), "ENGINE IN") {
		return nil // 已是无约束版本
	}
	// cookie_sessions 的外键引用 accounts；重建期间先关闭外键约束。
	if _, err := s.db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		_, _ = s.db.Exec(`PRAGMA foreign_keys = ON`)
		return err
	}
	defer func() {
		_ = tx.Rollback()
		_, _ = s.db.Exec(`PRAGMA foreign_keys = ON`)
	}()
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS invalidate_cookie_session`,
		// 不采用 RENAME 旧表的方式：SQLite 会把 cookie_sessions 的外键与
		// 触发器引用一并重写为临时表名，DROP 后即悬空。改为直接建新表、
		// 复制、删旧表、再改名，使外键引用名（accounts）保持不变。
		`CREATE TABLE accounts_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			engine TEXT NOT NULL,
			label TEXT NOT NULL,
			credentials TEXT NOT NULL DEFAULT '{}',
			enabled INTEGER NOT NULL DEFAULT 1,
			status TEXT NOT NULL DEFAULT 'unknown',
			detail TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`INSERT INTO accounts_new (id, engine, label, credentials, enabled, status, detail, created_at, updated_at)
			SELECT id, engine, label, credentials, enabled, status, detail, created_at, updated_at FROM accounts`,
		`DROP TABLE accounts`,
		`ALTER TABLE accounts_new RENAME TO accounts`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_accounts_engine_label ON accounts(engine, label)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("重建 accounts 表失败: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, _ = s.db.Exec(`PRAGMA foreign_keys = ON`)
	return nil
}

// ensureColumn 在列不存在时执行 ALTER TABLE ADD COLUMN。
func (s *Store) ensureColumn(table, column, ddl string) error {
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	exists := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		if name == column {
			exists = true
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + ddl)
	return err
}

// renameLegacyBillingColumns 把旧「Token 积分」列名原地改为微元列名。
// 新库直接按新列名建表，检测不到旧列时什么也不做。
func (s *Store) renameLegacyBillingColumns() error {
	for _, rename := range []struct{ table, from, to string }{
		{"api_keys", "token_limit", "cost_limit"},
		{"api_keys", "tokens_used", "cost_used"},
		{"usage_records", "charged_tokens", "cost_micros"},
		{"usage_records", "refunded_tokens", "refunded_micros"},
	} {
		cols, err := tableColumns(s.db, rename.table)
		if err != nil {
			return err
		}
		if !cols[rename.from] || cols[rename.to] {
			continue
		}
		if _, err := s.db.Exec(`ALTER TABLE ` + rename.table + ` RENAME COLUMN ` + rename.from + ` TO ` + rename.to); err != nil {
			return err
		}
	}
	return nil
}

func tableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func now() int64 { return time.Now().Unix() }
