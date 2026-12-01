package store

import (
	"path/filepath"
	"testing"
)

// TestSaveVideoOperationKeepsOtherWriterFields 归属表有两个写入方：网关记
// engine / model，引擎记 account_id / meta。空字段不覆盖已有值，
// 两边写入的先后顺序不影响最终结果。
func TestSaveVideoOperationKeepsOtherWriterFields(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.SaveVideoOperation(VideoOperationRecord{
		OperationID: "op-1", Engine: "flow", Model: "veo-3",
	}); err != nil {
		t.Fatalf("网关写入: %v", err)
	}
	if err := st.SaveVideoOperation(VideoOperationRecord{
		OperationID: "op-1", AccountID: "7", Meta: `{"project_id":"p1"}`,
	}); err != nil {
		t.Fatalf("引擎写入: %v", err)
	}

	rec, found, err := st.VideoOperation("op-1")
	if err != nil || !found {
		t.Fatalf("按 operation ID 查归属: found=%v err=%v", found, err)
	}
	if rec.Engine != "flow" || rec.Model != "veo-3" {
		t.Fatalf("引擎写的字段被覆盖了: %+v", rec)
	}
	if rec.AccountID != "7" || rec.Meta != `{"project_id":"p1"}` {
		t.Fatalf("引擎写的字段没落库: %+v", rec)
	}
}

// TestVideoOperationFindsByFileID 下载阶段手里只有成品文件 ID，
// 多数引擎的文件 ID 与任务 ID 不同。
func TestVideoOperationFindsByFileID(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.SaveVideoOperation(VideoOperationRecord{
		OperationID: "op-1", Engine: "flow", FileID: "media-9",
	}); err != nil {
		t.Fatal(err)
	}
	rec, found, err := st.VideoOperation("media-9")
	if err != nil || !found {
		t.Fatalf("按 file ID 查归属: found=%v err=%v", found, err)
	}
	if rec.Engine != "flow" || rec.OperationID != "op-1" {
		t.Fatalf("file ID 没查到原任务: %+v", rec)
	}
}

// TestPruneVideoOperationsKeepsRecent 清理只删过期的记录。
func TestPruneVideoOperationsKeepsRecent(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if err := st.SaveVideoOperation(VideoOperationRecord{OperationID: "old", Engine: "flow"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveVideoOperation(VideoOperationRecord{OperationID: "new", Engine: "flow"}); err != nil {
		t.Fatal(err)
	}
	// 老记录改时间戳，模拟一周前的任务。
	if _, err := st.db.Exec(`UPDATE video_operations SET created_at = 1 WHERE operation_id = 'old'`); err != nil {
		t.Fatal(err)
	}
	n, err := st.PruneVideoOperations(2)
	if err != nil {
		t.Fatalf("清理: %v", err)
	}
	if n != 1 {
		t.Fatalf("want 1 pruned, got %d", n)
	}
	if _, found, _ := st.VideoOperation("new"); !found {
		t.Fatal("近期记录不应被清理")
	}
}
