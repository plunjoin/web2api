// pb.go 手写的 protobuf 编解码与 Connect 帧。
//
// Cursor 的 agent 协议是 Connect 包裹的 protobuf，但字段定义只覆盖了一个完整
// proto 文件的极小一部分。这里按 magpie cursor 插件的实现逐字段拼：
// varint、定长 64 位、长度定界与定长 32 位，尾部残缺时丢弃已解析的部分而不报错。
package cursor

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sort"
)

// pb 是一个逐段拼接的 protobuf 消息。
type pb struct{ parts [][]byte }

func newPB() *pb { return &pb{} }

func (p *pb) push(b []byte) *pb {
	if len(b) > 0 {
		p.parts = append(p.parts, b)
	}
	return p
}

// uv 写一个无符号 varint。
func (p *pb) uv(v uint64) *pb {
	var out []byte
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return p.push(append(out, byte(v)))
}

func (p *pb) tag(num, wire int) *pb { return p.uv(uint64(num*8 + wire)) }

// varint 写一个 wire 0 字段。
func (p *pb) varint(num int, v uint64) *pb { return p.tag(num, 0).uv(v) }

// bytes 写一个 wire 2 字段，内容可以是字节串或另一个消息。
func (p *pb) bytes(num int, v any) *pb {
	var b []byte
	switch t := v.(type) {
	case nil:
	case []byte:
		b = t
	case *pb:
		if t != nil {
			b = t.done()
		}
	default:
		panic(fmt.Sprintf("cursor: pb.bytes 不接受 %T", v))
	}
	return p.tag(num, 2).uv(uint64(len(b))).push(b)
}

// str 写一个 UTF-8 字符串字段。
func (p *pb) str(num int, s string) *pb { return p.bytes(num, []byte(s)) }

// double 写一个小端双精度浮点字段（wire 1）。
func (p *pb) double(num int, v float64) *pb {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], math.Float64bits(v))
	return p.tag(num, 1).push(b[:])
}

// done 拼出完整消息。
func (p *pb) done() []byte {
	n := 0
	for _, b := range p.parts {
		n += len(b)
	}
	out := make([]byte, 0, n)
	for _, b := range p.parts {
		out = append(out, b...)
	}
	return out
}

// field 是从消息里解出的一个字段。
type field struct {
	num  int
	wire int
	n    uint64 // varint、fixed32 与 fixed64 的数值
	data []byte // wire 1/2 的原始字节
}

// fields 解析一个消息的字段。尾部残缺或遇到未知 wire 类型时返回已解析的部分。
func fields(b []byte) []field {
	var out []field
	i := 0
	uv := func() (uint64, bool) {
		var v uint64
		var shift uint
		for i < len(b) && shift < 64 {
			c := b[i]
			i++
			v |= uint64(c&0x7f) << shift
			if c < 0x80 {
				return v, true
			}
			shift += 7
		}
		return 0, false
	}
	for i < len(b) {
		key, ok := uv()
		if !ok {
			break
		}
		f := field{num: int(key / 8), wire: int(key % 8)}
		switch f.wire {
		case 0:
			v, ok := uv()
			if !ok {
				return out
			}
			f.n = v
		case 1:
			if i+8 > len(b) {
				return out
			}
			f.data = b[i : i+8]
			f.n = binary.LittleEndian.Uint64(f.data)
			i += 8
		case 2:
			l, ok := uv()
			if !ok || i+int(l) > len(b) {
				return out
			}
			f.data = b[i : i+int(l)]
			i += int(l)
		case 5:
			if i+4 > len(b) {
				return out
			}
			f.n = uint64(binary.LittleEndian.Uint32(b[i : i+4]))
			i += 4
		default:
			return out
		}
		out = append(out, f)
	}
	return out
}

// findField 返回指定编号的第一个字段。
func findField(fs []field, num int) *field {
	for i := range fs {
		if fs[i].num == num {
			return &fs[i]
		}
	}
	return nil
}

// pbStr 返回指定编号字段的 UTF-8 文本，没有则返回空串。
func pbStr(fs []field, num int) string {
	if f := findField(fs, num); f != nil {
		return string(f.data)
	}
	return ""
}

// pbNum 返回指定编号字段的整数值，没有则返回 0。
func pbNum(fs []field, num int) uint64 {
	if f := findField(fs, num); f != nil {
		return f.n
	}
	return 0
}

// pbValue 把任意 JSON 值编码成 google.protobuf.Value。
func pbValue(v any) *pb {
	switch t := v.(type) {
	case nil:
		return newPB().varint(1, 0)
	case float64:
		return newPB().double(2, t)
	case string:
		return newPB().str(3, t)
	case bool:
		n := uint64(0)
		if t {
			n = 1
		}
		return newPB().varint(4, n)
	case []any:
		l := newPB()
		for _, e := range t {
			l.bytes(1, pbValue(e))
		}
		return newPB().bytes(6, l)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		st := newPB()
		for _, k := range keys {
			st.bytes(1, newPB().str(1, k).bytes(2, pbValue(t[k])))
		}
		return newPB().bytes(5, st)
	default:
		return newPB().varint(1, 0)
	}
}

// pbAny 解码一个 google.protobuf.Value。
func pbAny(b []byte) any {
	for _, f := range fields(b) {
		switch f.num {
		case 1:
			return nil
		case 2:
			if len(f.data) == 8 {
				return math.Float64frombits(binary.LittleEndian.Uint64(f.data))
			}
			return float64(0)
		case 3:
			return string(f.data)
		case 4:
			return f.n != 0
		case 5:
			m := map[string]any{}
			for _, e := range fields(f.data) {
				if e.num != 1 {
					continue
				}
				kv := fields(e.data)
				if v := findField(kv, 2); v != nil {
					m[pbStr(kv, 1)] = pbAny(v.data)
				} else {
					m[pbStr(kv, 1)] = nil
				}
			}
			return m
		case 6:
			var l []any
			for _, e := range fields(f.data) {
				if e.num == 1 {
					l = append(l, pbAny(e.data))
				}
			}
			return l
		}
	}
	return nil
}

// frame 把一个消息包成 Connect 帧：5 字节头（标志位 + 大端长度）加载荷。
func frame(msg []byte) []byte {
	head := make([]byte, 5+len(msg))
	binary.BigEndian.PutUint32(head[1:], uint32(len(msg)))
	copy(head[5:], msg)
	return head
}

// frameMax 单帧载荷上限，超过视为流损坏。
const frameMax = 64 << 20

// frameReader 从字节流里逐帧读出 Connect 帧。
type frameReader struct {
	r   io.Reader
	buf []byte
}

// frameEvent 一个 Connect 帧：普通消息，或流结束帧（载荷是 JSON）。
type frameEvent struct {
	end  bool
	data []byte
}

// next 读出下一帧。io.EOF 表示流正常结束；帧不完整或超限返回错误。
func (f *frameReader) next() (frameEvent, error) {
	tmp := make([]byte, 32*1024)
	for {
		if len(f.buf) >= 5 {
			n := binary.BigEndian.Uint32(f.buf[1:5])
			if n > frameMax {
				return frameEvent{}, fmt.Errorf("流损坏：单帧超过 %d 字节", frameMax)
			}
			if len(f.buf) >= 5+int(n) {
				flags := f.buf[0]
				data := f.buf[5 : 5+n]
				f.buf = f.buf[5+n:]
				if flags&1 != 0 {
					gr, err := gzip.NewReader(bytes.NewReader(data))
					if err != nil {
						return frameEvent{}, fmt.Errorf("解压帧失败: %w", err)
					}
					data, err = io.ReadAll(gr)
					_ = gr.Close()
					if err != nil {
						return frameEvent{}, fmt.Errorf("解压帧失败: %w", err)
					}
				}
				return frameEvent{end: flags&2 != 0, data: data}, nil
			}
		}
		n, err := f.r.Read(tmp)
		if n > 0 {
			f.buf = append(f.buf, tmp[:n]...)
		}
		if err != nil {
			if err == io.EOF {
				if len(f.buf) > 0 {
					return frameEvent{}, fmt.Errorf("unexpected EOF")
				}
				return frameEvent{}, io.EOF
			}
			return frameEvent{}, err
		}
	}
}
