package mmdb

import (
	"encoding/binary"
	"math"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// ---- minimal MMDB writer for tests ----

func ctrl(typ, size int) []byte {
	if size < 29 {
		return []byte{byte(typ<<5 | size)}
	}
	if size < 285 {
		return []byte{byte(typ<<5 | 29), byte(size - 29)}
	}
	v := size - 285
	return []byte{byte(typ<<5 | 30), byte(v >> 8), byte(v)}
}

func encStr(s string) []byte { return append(ctrl(2, len(s)), s...) }

func encUint32(v uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	i := 0
	for i < 3 && b[i] == 0 {
		i++
	}
	return append(ctrl(6, 4-i), b[i:]...)
}

func encUint16(v uint16) []byte {
	if v < 256 {
		return append(ctrl(5, 1), byte(v))
	}
	return append(ctrl(5, 2), byte(v>>8), byte(v))
}

func encDouble(f float64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], math.Float64bits(f))
	return append(ctrl(3, 8), b[:]...)
}

func encBool(v bool) []byte {
	// boolean is type 14 = extended byte 7 (type = extByte + 7);
	// control type 0, size field holds the 0/1 value.
	s := 0
	if v {
		s = 1
	}
	return []byte{byte(s), 7}
}

func encArray(items ...[]byte) []byte {
	// array is type 11 = extended byte 4 (type = extByte + 7).
	out := ctrl(0, len(items))
	out = append(out, 4)
	for _, it := range items {
		out = append(out, it...)
	}
	return out
}

func encMap(pairs ...any) []byte {
	out := ctrl(7, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, encStr(pairs[i].(string))...)
		out = append(out, pairs[i+1].([]byte)...)
	}
	return out
}

func encPtr(offset int) []byte {
	// pointer type 1, 11-bit form for offset < 2048
	return []byte{byte(1<<5 | (offset >> 8 & 0x7)), byte(offset)}
}

type nodeVal struct {
	kind int // 0 empty, 1 node, 2 data
	idx  int // node index or data offset
}

type builder struct {
	nodes [][2]nodeVal
}

func newBuilder() *builder {
	return &builder{nodes: [][2]nodeVal{{{0, 0}, {0, 0}}}}
}

func (b *builder) insert(bits []int, dataOffset int) {
	node := 0
	for i, bit := range bits {
		last := i == len(bits)-1
		cur := b.nodes[node][bit]
		if last {
			b.nodes[node][bit] = nodeVal{2, dataOffset}
			return
		}
		if cur.kind != 1 {
			b.nodes = append(b.nodes, [2]nodeVal{{0, 0}, {0, 0}})
			cur = nodeVal{1, len(b.nodes) - 1}
			b.nodes[node][bit] = cur
		}
		node = cur.idx
	}
}

func ipBits(ip net.IP, prefix int) []int {
	ip = ip.To16()
	bits := make([]int, prefix)
	for i := 0; i < prefix; i++ {
		bits[i] = int(ip[i/8] >> (7 - i%8) & 1)
	}
	return bits
}

func (b *builder) serialize(recordSize int, data []byte) []byte {
	nodeCount := len(b.nodes)
	resolve := func(v nodeVal) uint32 {
		switch v.kind {
		case 1:
			return uint32(v.idx)
		case 2:
			return uint32(nodeCount + 16 + v.idx)
		default:
			return uint32(nodeCount)
		}
	}
	var out []byte
	for _, n := range b.nodes {
		l, r := resolve(n[0]), resolve(n[1])
		switch recordSize {
		case 24:
			out = append(out, byte(l>>16), byte(l>>8), byte(l), byte(r>>16), byte(r>>8), byte(r))
		case 28:
			out = append(out, byte(l>>16), byte(l>>8), byte(l),
				byte((l>>24&0xf)<<4|(r>>24&0xf)),
				byte(r>>16), byte(r>>8), byte(r))
		case 32:
			var buf [8]byte
			binary.BigEndian.PutUint32(buf[0:4], l)
			binary.BigEndian.PutUint32(buf[4:8], r)
			out = append(out, buf[:]...)
		}
	}
	out = append(out, make([]byte, 16)...) // data separator
	out = append(out, data...)
	meta := encMap(
		"binary_format_major_version", encUint16(2),
		"binary_format_minor_version", encUint16(0),
		"build_epoch", encUint32(1700000000),
		"database_type", encStr("GeoLite2-City"),
		"description", encMap("en", encStr("Test")),
		"ip_version", encUint16(6),
		"languages", encArray(encStr("en")),
		"node_count", encUint32(uint32(nodeCount)),
		"record_size", encUint16(uint16(recordSize)),
	)
	out = append(out, []byte("\xab\xcd\xefMaxMind.com")...)
	out = append(out, meta...)
	return out
}

func buildTestDB(t *testing.T, recordSize int) string {
	t.Helper()
	// data section: record A, then record B (country name via pointer
	// to a standalone string placed after B's map skeleton is complex;
	// instead B points at A's "China" string offset computed below).
	namesA := encMap("en", encStr("China"), "zh-CN", encStr("中国"))
	recA := encMap(
		"country", encMap("names", namesA),
		"subdivisions", encArray(encMap("names", encMap("en", encStr("Beijing")))),
		"city", encMap("names", encMap("en", encStr("Beijing"), "zh-CN", encStr("北京"))),
		"latitude", encDouble(39.9),
		"count", encUint32(42),
		"ok", encBool(true),
	)
	// offset of "China" string value inside data section:
	// recA = map ctrl(1) + "country" key + map ctrl(1) + "names" key +
	// map ctrl(1) + "en" key, then the string.
	chinaOff := 1 + len(encStr("country")) + 1 + len(encStr("names")) + 1 + len(encStr("en"))
	recB := encMap("country", encMap("names", encMap("en", encPtr(chinaOff))))
	data := append(append([]byte{}, recA...), recB...)
	offB := len(recA)

	b := newBuilder()
	b.insert(ipBits(net.ParseIP("1.2.3.0"), 120), 0)    // ::ffff:1.2.3.0/120 via v4-mapped bits
	b.insert(ipBits(net.ParseIP("5.6.0.0"), 112), offB) // ::ffff:5.6.0.0/112
	b.insert(ipBits(net.ParseIP("2001:db8::"), 32), offB)

	path := filepath.Join(t.TempDir(), "test.mmdb")
	if err := os.WriteFile(path, b.serialize(recordSize, data), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLookup(t *testing.T) {
	for _, rs := range []int{24, 28, 32} {
		r, err := Open(buildTestDB(t, rs))
		if err != nil {
			t.Fatalf("record_size %d: Open: %v", rs, err)
		}
		var rec map[string]any
		if err := r.Lookup(net.ParseIP("1.2.3.4"), &rec); err != nil {
			t.Fatalf("record_size %d: Lookup: %v", rs, err)
		}
		country, _ := rec["country"].(map[string]any)
		names, _ := country["names"].(map[string]any)
		if names["en"] != "China" || names["zh-CN"] != "中国" {
			t.Fatalf("record_size %d: names = %v", rs, names)
		}
		subs, _ := rec["subdivisions"].([]any)
		if len(subs) != 1 {
			t.Fatalf("record_size %d: subdivisions = %v", rs, rec["subdivisions"])
		}
		if rec["latitude"] != 39.9 {
			t.Fatalf("record_size %d: latitude = %v (%T)", rs, rec["latitude"], rec["latitude"])
		}
		if rec["ok"] != true {
			t.Fatalf("record_size %d: ok = %v", rs, rec["ok"])
		}
		// pointer record
		rec = nil
		if err := r.Lookup(net.ParseIP("5.6.7.8"), &rec); err != nil {
			t.Fatal(err)
		}
		country, _ = rec["country"].(map[string]any)
		names, _ = country["names"].(map[string]any)
		if names["en"] != "China" {
			t.Fatalf("record_size %d: pointer names = %v", rs, names)
		}
		// native IPv6
		rec = nil
		if err := r.Lookup(net.ParseIP("2001:db8::1"), &rec); err != nil {
			t.Fatal(err)
		}
		if rec == nil {
			t.Fatalf("record_size %d: IPv6 lookup returned no record", rs)
		}
		// no match: nil record, no error
		rec = nil
		if err := r.Lookup(net.ParseIP("9.9.9.9"), &rec); err != nil {
			t.Fatal(err)
		}
		if rec != nil {
			t.Fatalf("record_size %d: unexpected record %v", rs, rec)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenErrors(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "nope.mmdb")); err == nil {
		t.Fatal("Open missing file should error")
	}
	bad := filepath.Join(t.TempDir(), "bad.mmdb")
	if err := os.WriteFile(bad, []byte("not a database at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(bad); err == nil {
		t.Fatal("Open corrupt file should error")
	}
}
