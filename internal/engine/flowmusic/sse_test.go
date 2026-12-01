package flowmusic

import (
	"strings"
	"testing"
)

func TestReadSSE(t *testing.T) {
	stream := ": ping\n\nevent: begin\ndata: {}\n\nid: 7\nevent: message\ndata: {\"a\":\ndata: 1}\n\n: ping\n\nevent: final\ndata: {}\n\n"
	var got []sseEvent
	if err := readSSE(strings.NewReader(stream), func(ev sseEvent) bool { got = append(got, ev); return true }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Event != "begin" || got[1].ID != "7" || got[1].Data != "{\"a\":\n1}" || got[2].Event != "final" {
		t.Fatalf("events = %+v", got)
	}
	// 回调返回 false 时停止
	n := 0
	_ = readSSE(strings.NewReader(stream), func(ev sseEvent) bool { n++; return false })
	if n != 1 {
		t.Fatalf("应在第一条事件后停止, n=%d", n)
	}
}

func TestFindSongResultForms(t *testing.T) {
	full := `{"kind":"request","parts":[{"part_kind":"tool-return","tool_name":"audio__create_song","content":{"status":"success","operation_id":"op-a","operation_id_b":"op-b","clip_id_b":"clip-b","a_b_test_id":"ab"}}]}`
	r := findSongResult(full)
	if r == nil || r.OperationID != "op-a" || r.OperationIDB != "op-b" || r.ClipIDB != "clip-b" || r.ABTestID != "ab" {
		t.Fatalf("full = %+v", r)
	}
	if v := r.versions(); len(v) != 2 || v[0].Variant != "a" || v[1].Variant != "b" {
		t.Fatalf("versions = %+v", v)
	}
	delta := `{"index":1,"status":"final","part":{"part_kind":"tool-return","tool_name":"audio__create_song","content":"{\"status\":\"success\",\"operation_id\":\"op-x\"}"}}`
	if r := findSongResult(delta); r == nil || r.OperationID != "op-x" {
		t.Fatalf("delta = %+v", r)
	}
	extra := `{"parts":[{"part_kind":"tool-return","content":{"status":"success","operation_id":"op-a","clip_id":"c1","clip_ids":["c1","c2"]}}]}`
	if v := findSongResult(extra).versions(); len(v) != 2 || v[1].ClipID != "c2" {
		t.Fatalf("clip_ids 容错: %+v", v)
	}
	echo := `{"kind":"request","parts":[{"part_kind":"tool-call","tool_name":"audio__create_song","args":{"sound_prompt":"x"}}]}`
	if r := findSongResult(echo); r != nil {
		t.Fatalf("参数回显不应当作结果: %+v", r)
	}
	unmarked := `{"parts":[{"content":{"status":"success","operation_id":"op-u"}}]}`
	if r := findSongResult(unmarked); r == nil || r.OperationID != "op-u" {
		t.Fatalf("无 part_kind 容错: %+v", r)
	}
}
