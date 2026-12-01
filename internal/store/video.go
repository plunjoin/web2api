package store

import (
	"database/sql"
	"errors"
	"strings"
)

// VideoOperationRecord 视频长任务的持久记录。
//
// 视频是「提交 → 轮询 → 下载」三段式，后两段必须回到提交任务的那家供应商。
// 表里的 engine 就是这条任务的归属：提交成功时写入，轮询与下载时按
// operation_id / file_id 精确查回，而不是挨个引擎去试——试出来的错误属于
// 别的引擎，会把真实原因盖掉。
//
// 一条记录有两个写入方：网关记归属（engine / model），引擎记自己的绑定细节
// （account_id / meta）。因此 SaveVideoOperation 的语义是「空字段不覆盖已有
// 值」，两边的写入顺序不影响结果。
type VideoOperationRecord struct {
	// OperationID 供应商返回的任务 ID（主键）。
	OperationID string `json:"operation_id"`
	// Engine 承接该任务的引擎名（aistudio / flow / custom …）。
	Engine string `json:"engine"`
	// AccountID 提交任务时用的引擎内账号 ID（对存储层是不透明字符串）。
	AccountID string `json:"account_id,omitempty"`
	// Model 任务使用的模型 ID。
	Model string `json:"model,omitempty"`
	// FileID 成品文件 ID。多数引擎的文件 ID 与任务 ID 不同，下载时按它查归属。
	FileID string `json:"file_id,omitempty"`
	// Meta 引擎自用的绑定数据（JSON 文本）。Flow 用它存 project_id / model_id，
	// 让任务在网关重启后仍能轮询。
	Meta string `json:"meta,omitempty"`
	// CreatedAt 任务创建时间（Unix 秒）。
	CreatedAt int64 `json:"created_at"`
	// UpdatedAt 最近一次更新时间（Unix 秒）。
	UpdatedAt int64 `json:"updated_at"`
}

// SaveVideoOperation 写入或更新一条视频任务记录。
// 空字段不覆盖已有值，多写入方可以各写各的列。
func (s *Store) SaveVideoOperation(rec VideoOperationRecord) error {
	rec.OperationID = strings.TrimSpace(rec.OperationID)
	if rec.OperationID == "" {
		return errors.New("operation_id 不能为空")
	}
	ts := now()
	if rec.CreatedAt == 0 {
		rec.CreatedAt = ts
	}
	rec.UpdatedAt = ts
	_, err := s.db.Exec(`INSERT INTO video_operations
		(operation_id, engine, account_id, model, file_id, meta, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(operation_id) DO UPDATE SET
			engine     = CASE WHEN excluded.engine     <> '' THEN excluded.engine     ELSE video_operations.engine     END,
			account_id = CASE WHEN excluded.account_id <> '' THEN excluded.account_id ELSE video_operations.account_id END,
			model      = CASE WHEN excluded.model      <> '' THEN excluded.model      ELSE video_operations.model      END,
			file_id    = CASE WHEN excluded.file_id    <> '' THEN excluded.file_id    ELSE video_operations.file_id    END,
			meta       = CASE WHEN excluded.meta       <> '' THEN excluded.meta       ELSE video_operations.meta       END,
			updated_at = excluded.updated_at`,
		rec.OperationID, strings.TrimSpace(rec.Engine), strings.TrimSpace(rec.AccountID),
		strings.TrimSpace(rec.Model), strings.TrimSpace(rec.FileID), strings.TrimSpace(rec.Meta),
		rec.CreatedAt, rec.UpdatedAt)
	return err
}

// VideoOperation 按 operation ID 查任务；没有时按 file ID 再查一次。
// 多数引擎的成品文件 ID 与任务 ID 不同，下载阶段只能拿到 file ID。
func (s *Store) VideoOperation(id string) (VideoOperationRecord, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return VideoOperationRecord{}, false, nil
	}
	rec, found, err := s.videoOperationBy(`operation_id`, id)
	if err != nil || found {
		return rec, found, err
	}
	return s.videoOperationBy(`file_id`, id)
}

func (s *Store) videoOperationBy(column, value string) (VideoOperationRecord, bool, error) {
	row := s.db.QueryRow(`SELECT operation_id, engine, account_id, model, file_id, meta, created_at, updated_at
		FROM video_operations WHERE `+column+` = ? LIMIT 1`, value)
	var rec VideoOperationRecord
	err := row.Scan(&rec.OperationID, &rec.Engine, &rec.AccountID, &rec.Model,
		&rec.FileID, &rec.Meta, &rec.CreatedAt, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return VideoOperationRecord{}, false, nil
	}
	if err != nil {
		return VideoOperationRecord{}, false, err
	}
	return rec, true, nil
}

// VideoOperations 返回全部视频任务记录。
// 引擎启动时用它把上次的绑定读回来，重启后仍能轮询在跑的任务。
func (s *Store) VideoOperations() ([]VideoOperationRecord, error) {
	rows, err := s.db.Query(`SELECT operation_id, engine, account_id, model, file_id, meta, created_at, updated_at
		FROM video_operations ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VideoOperationRecord
	for rows.Next() {
		var rec VideoOperationRecord
		if err := rows.Scan(&rec.OperationID, &rec.Engine, &rec.AccountID, &rec.Model,
			&rec.FileID, &rec.Meta, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// PruneVideoOperations 删除早于 before（Unix 秒）的任务记录，返回删除条数。
// 视频任务几分钟内就结束，保留一周足够覆盖迟到的轮询。
func (s *Store) PruneVideoOperations(before int64) (int, error) {
	res, err := s.db.Exec(`DELETE FROM video_operations WHERE created_at < ?`, before)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
