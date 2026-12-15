package cursor

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"io"
	"math"
	"strings"
	"testing"
)

func TestPBRoundTrip(t *testing.T) {
	msg := newPB().
		varint(1, 300).
		str(2, "你好").
		double(3, 1.5).
		bytes(4, newPB().str(1, "inner")).
		done()
	fs := fields(msg)
	if pbNum(fs, 1) != 300 {
		t.Fatalf("varint = %d", pbNum(fs, 1))
	}
	if pbStr(fs, 2) != "你好" {
		t.Fatalf("string = %q", pbStr(fs, 2))
	}
	f := findField(fs, 3)
	if f == nil || f.wire != 1 || math.Float64frombits(binary.LittleEndian.Uint64(f.data)) != 1.5 {
		t.Fatalf("double = %+v", f)
	}
	if pbStr(fields(findField(fs, 4).data), 1) != "inner" {
		t.Fatal("nested message lost")
	}
}

func TestPBValueRoundTrip(t *testing.T) {
	got := pbAny(pbValue(map[string]any{
		"b":    "x",
		"a":    1.5,
		"z":    nil,
		"on":   true,
		"off":  false,
		"list": []any{"p", 2.0, nil},
		"nest": map[string]any{"k": "v"},
	}).done())
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("got %T", got)
	}
	if m["b"] != "x" || m["a"] != 1.5 || m["z"] != nil || m["on"] != true || m["off"] != false {
		t.Fatalf("scalars = %#v", m)
	}
	list, _ := m["list"].([]any)
	if len(list) != 3 || list[0] != "p" || list[1] != 2.0 || list[2] != nil {
		t.Fatalf("list = %#v", list)
	}
	nest, _ := m["nest"].(map[string]any)
	if nest["k"] != "v" {
		t.Fatalf("nest = %#v", nest)
	}

	// 地图按键排序编码，同一份值两次编出来一样。
	encoded := pbValue(map[string]any{"b": "x", "a": "y"}).done()
	again := pbValue(map[string]any{"a": "y", "b": "x"}).done()
	if !bytes.Equal(encoded, again) {
		t.Fatal("map encoding is not stable")
	}
}

func TestFieldsStopsOnTruncationAndUnknownWire(t *testing.T) {
	good := newPB().str(1, "ok").done()
	truncated := append(append([]byte{}, good...), byte(2<<3|2), 10)
	fs := fields(truncated)
	if len(fs) != 1 || pbStr(fs, 1) != "ok" {
		t.Fatalf("truncated = %+v", fs)
	}
	unknown := append(append([]byte{}, good...), byte(2<<3|3))
	fs = fields(unknown)
	if len(fs) != 1 || pbStr(fs, 1) != "ok" {
		t.Fatalf("unknown wire = %+v", fs)
	}
}

func TestFrameReader(t *testing.T) {
	payload := newPB().str(1, "hi").done()
	var gz bytes.Buffer
	w := gzip.NewWriter(&gz)
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	compressed := gz.Bytes()

	plain := frame(payload)
	gzipped := frame(compressed)
	gzipped[0] = 1
	ended := frame([]byte("{}"))
	ended[0] = 2
	both := frame(compressed)
	both[0] = 3

	all := append(append(append(plain, gzipped...), ended...), both...)
	fr := &frameReader{r: &byteReader{b: all}}
	first, err := fr.next()
	if err != nil || first.end || !bytes.Equal(first.data, payload) {
		t.Fatalf("plain = %+v %v", first, err)
	}
	second, err := fr.next()
	if err != nil || second.end || !bytes.Equal(second.data, payload) {
		t.Fatalf("gzip = %+v %v", second, err)
	}
	third, err := fr.next()
	if err != nil || !third.end || string(third.data) != "{}" {
		t.Fatalf("end = %+v %v", third, err)
	}
	fourth, err := fr.next()
	if err != nil || !fourth.end || !bytes.Equal(fourth.data, payload) {
		t.Fatalf("gzip+end = %+v %v", fourth, err)
	}
	if _, err := fr.next(); err != io.EOF {
		t.Fatalf("clean end = %v", err)
	}
}

func TestFrameReaderRejectsOversizeAndTruncation(t *testing.T) {
	head := make([]byte, 5)
	binary.BigEndian.PutUint32(head[1:], frameMax+1)
	fr := &frameReader{r: bytes.NewReader(head)}
	_, err := fr.next()
	if err == nil || !strings.Contains(err.Error(), "流损坏") {
		t.Fatalf("oversize = %v", err)
	}

	short := frame([]byte("abcd"))[:7] // 头说明 4 字节，实际只到 2 字节
	fr = &frameReader{r: bytes.NewReader(short)}
	_, err = fr.next()
	if err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatalf("truncated = %v", err)
	}
}

// byteReader 每次只交出一个字节，确认跨读也能拼出完整帧。
type byteReader struct{ b []byte }

func (r *byteReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = r.b[0]
	r.b = r.b[1:]
	return 1, nil
}
