package provider

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"web2api/internal/engine"
	"web2api/internal/store"
)

// owningVideoEngine 是一个会记账的假视频引擎：谁接了这个任务，
// 轮询和下载就只认谁；别的引擎来问只会得到「不认识这个任务」。
type owningVideoEngine struct {
	fakeEngine
	polled  []string
	fetched []string
	known   map[string]bool
}

func (v *owningVideoEngine) SubmitVideo(_ context.Context, request engine.VideoRequest) (engine.VideoOperation, error) {
	return engine.VideoOperation{ID: "op-" + v.name, Model: request.Model}, nil
}

func (v *owningVideoEngine) PollVideo(_ context.Context, operationID string) (engine.VideoOperation, error) {
	v.polled = append(v.polled, operationID)
	if !v.known[operationID] {
		return engine.VideoOperation{}, errors.New(v.name + ": 未知的视频任务 " + operationID)
	}
	return engine.VideoOperation{
		ID:    operationID,
		Done:  true,
		Model: "veo-3",
		File:  &engine.VideoFile{ID: "file-" + operationID, MIME: "video/mp4"},
	}, nil
}

func (v *owningVideoEngine) FetchVideoFile(_ context.Context, fileID string) (engine.MediaStream, error) {
	v.fetched = append(v.fetched, fileID)
	return engine.MediaStream{Name: fileID, MIME: "video/mp4"}, nil
}

// VideoCapabilities 测试桩没有参数约束，返回零值。
func (v *owningVideoEngine) VideoCapabilities(string) engine.VideoCapabilities {
	return engine.VideoCapabilities{}
}

// 提交之后，轮询与下载都必须回到提交任务的那家引擎。
// 靠「挨个引擎去试」定位归属时，别的引擎的报错会盖掉真实原因。
func TestVideoOwnershipRoutesPollAndDownloadToSubmitter(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	owner := &owningVideoEngine{fakeEngine: fakeEngine{name: "flow", ready: true, models: []string{"veo-3"}}, known: map[string]bool{}}
	other := &owningVideoEngine{fakeEngine: fakeEngine{name: "flowb", ready: true, models: []string{"veo-3"}}, known: map[string]bool{}}
	m := newTestManager(owner, other)
	m.st = st

	op, err := m.GenerateVideo(context.Background(), engine.VideoRequest{Model: "veo-3", Prompt: "a cat"})
	if err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	if op.ID != "op-flow" {
		t.Fatalf("want op-flow, got %+v", op)
	}
	owner.known[op.ID] = true

	poll, err := m.GetGenerateVideoOperation(context.Background(), op.ID)
	if err != nil {
		t.Fatalf("轮询失败: %v", err)
	}
	if !poll.Done || poll.File == nil {
		t.Fatalf("轮询应返回带成品的完成态: %+v", poll)
	}
	if len(owner.polled) != 1 || len(other.polled) != 0 {
		t.Fatalf("只该问提交方一次: owner=%v other=%v", owner.polled, other.polled)
	}

	// 成品文件 ID 与任务 ID 不同，下载阶段手里只有文件 ID。
	if _, err := m.DownloadVideoFile(context.Background(), poll.File.ID); err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	if len(owner.fetched) != 1 || owner.fetched[0] != poll.File.ID {
		t.Fatalf("下载应回到提交方: %v", owner.fetched)
	}
}

// 归属表里没有记录（表建立前的老任务）时，才退回逐个引擎试探。
func TestVideoOwnershipFallsBackWhenNoRecord(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	first := &owningVideoEngine{fakeEngine: fakeEngine{name: "flow", ready: true}, known: map[string]bool{}}
	second := &owningVideoEngine{fakeEngine: fakeEngine{name: "flowb", ready: true}, known: map[string]bool{"op-legacy": true}}
	m := newTestManager(first, second)
	m.st = st

	poll, err := m.GetGenerateVideoOperation(context.Background(), "op-legacy")
	if err != nil {
		t.Fatalf("兜底轮询失败: %v", err)
	}
	if poll.ID != "op-legacy" {
		t.Fatalf("want op-legacy, got %+v", poll)
	}
	if len(first.polled) != 1 || len(second.polled) != 1 {
		t.Fatalf("没有归属记录时应逐个试: first=%v second=%v", first.polled, second.polled)
	}
}
