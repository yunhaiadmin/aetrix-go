// Package mmdb 是标准库手写的 MaxMind DB (.mmdb) 只读解析器
// （工程攻坚批 14 剥离 github.com/oschwald/maxminddb-golang；
// 生产 geoip_provider=none，但 mmdb 是可配置能力，保功能不删
// 选项）。实现规格子集：24/28/32 位记录、IPv4/IPv6 搜索树
// （IPv4 在 IPv6 树里走 ::ffff:0:0/96 起点）、数据段指针与
// 全部标量/容器类型解码到 any（map[string]any / []any /
// string / bool / []byte / int32 / uint64 / float32 / float64）。
// 文件整读入内存（GeoLite2-City 约 60MB，与原库 mmap 的内存
// 口径不同；本仓只在 provider=mmdb 时打开，默认 none 不读）。
package mmdb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"os"
)

var metadataMarker = []byte("\xab\xcd\xefMaxMind.com")

const dataSeparatorSize = 16

// Reader 是打开的 MMDB 数据库。并发 Lookup 安全。
type Reader struct {
	data       []byte
	nodeCount  uint32
	recordSize int // bits: 24/28/32
	ipVersion  int
	treeSize   int // bytes
	ipv4Start  uint32
}

// Open 读入并校验 MMDB 文件（元数据段）。
func Open(path string) (*Reader, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	idx := bytes.LastIndex(data, metadataMarker)
	if idx < 0 {
		return nil, errors.New("mmdb: metadata marker not found, not a MaxMind DB file")
	}
	metaOff := idx + len(metadataMarker)
	metaVal, _, err := decode(data, metaOff, 0)
	if err != nil {
		return nil, fmt.Errorf("mmdb: decode metadata: %w", err)
	}
	meta, ok := metaVal.(map[string]any)
	if !ok {
		return nil, errors.New("mmdb: metadata is not a map")
	}
	r := &Reader{data: data}
	r.nodeCount = uint32(metaUint(meta, "node_count"))
	r.recordSize = int(metaUint(meta, "record_size"))
	r.ipVersion = int(metaUint(meta, "ip_version"))
	if major := metaUint(meta, "binary_format_major_version"); major != 2 {
		return nil, fmt.Errorf("mmdb: unsupported binary format major version %d", major)
	}
	if r.recordSize != 24 && r.recordSize != 28 && r.recordSize != 32 {
		return nil, fmt.Errorf("mmdb: unsupported record size %d", r.recordSize)
	}
	if r.ipVersion != 4 && r.ipVersion != 6 {
		return nil, fmt.Errorf("mmdb: unsupported IP version %d", r.ipVersion)
	}
	r.treeSize = int(r.nodeCount) * r.recordSize / 4
	if r.treeSize+dataSeparatorSize > len(data) {
		return nil, errors.New("mmdb: file truncated before data section")
	}
	r.ipv4Start = r.findIPv4Start()
	return r, nil
}

func metaUint(meta map[string]any, key string) uint64 {
	switch v := meta[key].(type) {
	case uint64:
		return v
	case uint32:
		return uint64(v)
	case int32:
		if v > 0 {
			return uint64(v)
		}
	}
	return 0
}

// Close 释放内存引用（整读入内存，无文件句柄）。
func (r *Reader) Close() error {
	r.data = nil
	return nil
}

// findIPv4Start 走 ::ffff:0:0/96（80 个 0 位 + 16 个 1 位）
// 定位 IPv4 子树起点；途中命中数据/空记录则以该值为起点。
func (r *Reader) findIPv4Start() uint32 {
	if r.ipVersion != 6 {
		return 0
	}
	node := uint32(0)
	for i := 0; i < 96 && node < r.nodeCount; i++ {
		bit := 0
		if i >= 80 {
			bit = 1
		}
		node = r.readNode(node, bit)
	}
	return node
}

func (r *Reader) readNode(node uint32, bit int) uint32 {
	// 每节点两条记录，recordSize 位一条。
	byteOff := int(node) * r.recordSize / 4
	switch r.recordSize {
	case 24:
		off := byteOff + bit*3
		return uint32(r.data[off])<<16 | uint32(r.data[off+1])<<8 | uint32(r.data[off+2])
	case 28:
		mid := r.data[byteOff+3]
		if bit == 0 {
			return uint32(mid>>4)<<24 | uint32(r.data[byteOff])<<16 |
				uint32(r.data[byteOff+1])<<8 | uint32(r.data[byteOff+2])
		}
		return uint32(mid&0x0f)<<24 | uint32(r.data[byteOff+4])<<16 |
			uint32(r.data[byteOff+5])<<8 | uint32(r.data[byteOff+6])
	default: // 32
		return binary.BigEndian.Uint32(r.data[byteOff+bit*4:])
	}
}

// Lookup 查 IP 的记录并写入 *result（无记录时 *result 保持
// nil、无错误，与原库口径一致）。
func (r *Reader) Lookup(ip net.IP, result *map[string]any) error {
	if r.data == nil {
		return errors.New("mmdb: reader is closed")
	}
	if ip == nil {
		return errors.New("mmdb: invalid IP")
	}
	var node uint32
	var bits []byte
	if ip4 := ip.To4(); ip4 != nil {
		node = r.ipv4Start
		bits = ip4
	} else {
		if r.ipVersion == 4 {
			return errors.New("mmdb: IPv6 address in IPv4-only database")
		}
		bits = ip.To16()
	}
	for i := 0; i < len(bits)*8 && node < r.nodeCount; i++ {
		bit := int(bits[i/8] >> (7 - i%8) & 1)
		node = r.readNode(node, bit)
	}
	if node == r.nodeCount {
		return nil // 空记录
	}
	if node < r.nodeCount {
		return nil // 前缀比地址长，同样视为无记录
	}
	// 数据指针：绝对偏移 = treeSize + (node - nodeCount)
	// （nodeCount+16+dataOffset 的 16 与数据段分隔符抵消）。
	off := r.treeSize + int(node-r.nodeCount)
	dataBase := r.treeSize + dataSeparatorSize
	val, _, err := decode(r.data, off, dataBase)
	if err != nil {
		return fmt.Errorf("mmdb: decode record: %w", err)
	}
	m, ok := val.(map[string]any)
	if !ok {
		return fmt.Errorf("mmdb: record is %T, want map", val)
	}
	*result = m
	return nil
}

// decode 解码 data[off:] 处的一个值，返回新偏移。dataBase 是
// 数据段起点（指针偏移的基准）；元数据解码时传 0（元数据
// 内指针按文件绝对偏移，本仓构造的元数据无指针）。
func decode(data []byte, off, dataBase int) (any, int, error) {
	if off < 0 || off >= len(data) {
		return nil, off, errors.New("offset out of bounds")
	}
	ctrl := data[off]
	off++
	typ := int(ctrl >> 5)
	size := int(ctrl & 0x1f)
	if typ == 0 { // extended
		if off >= len(data) {
			return nil, off, errors.New("truncated extended type")
		}
		typ = int(data[off]) + 7
		off++
	}
	if typ == 1 { // pointer，size 位另有编码
		ptrSize := (size >> 3) & 0x3
		base := size & 0x7
		var ptr int
		switch ptrSize {
		case 0:
			if off+1 > len(data) {
				return nil, off, errors.New("truncated pointer")
			}
			ptr = base<<8 | int(data[off])
			off++
		case 1:
			if off+2 > len(data) {
				return nil, off, errors.New("truncated pointer")
			}
			ptr = (base<<16 | int(data[off])<<8 | int(data[off+1])) + 2048
			off += 2
		case 2:
			if off+3 > len(data) {
				return nil, off, errors.New("truncated pointer")
			}
			ptr = (base<<24 | int(data[off])<<16 | int(data[off+1])<<8 | int(data[off+2])) + 526336
			off += 3
		default:
			if off+4 > len(data) {
				return nil, off, errors.New("truncated pointer")
			}
			ptr = int(binary.BigEndian.Uint32(data[off:]))
			off += 4
		}
		val, _, err := decode(data, dataBase+ptr, dataBase)
		return val, off, err
	}
	// size 解码（boolean 的 size 是值本身，不走此路）
	if typ != 14 {
		switch size {
		case 29:
			if off+1 > len(data) {
				return nil, off, errors.New("truncated size")
			}
			size = 29 + int(data[off])
			off++
		case 30:
			if off+2 > len(data) {
				return nil, off, errors.New("truncated size")
			}
			size = 285 + int(binary.BigEndian.Uint16(data[off:]))
			off += 2
		case 31:
			if off+3 > len(data) {
				return nil, off, errors.New("truncated size")
			}
			size = 65821 + int(data[off])<<16 + int(data[off+1])<<8 + int(data[off+2])
			off += 3
		}
	}
	need := func(n int) error {
		if off+n > len(data) {
			return errors.New("truncated value")
		}
		return nil
	}
	switch typ {
	case 2: // utf8_string
		if err := need(size); err != nil {
			return nil, off, err
		}
		return string(data[off : off+size]), off + size, nil
	case 3: // double
		if err := need(size); err != nil {
			return nil, off, err
		}
		var buf [8]byte
		copy(buf[8-size:], data[off:off+size])
		return math.Float64frombits(binary.BigEndian.Uint64(buf[:])), off + size, nil
	case 4: // bytes
		if err := need(size); err != nil {
			return nil, off, err
		}
		return append([]byte(nil), data[off:off+size]...), off + size, nil
	case 5, 6, 9: // uint16 / uint32 / uint64
		if err := need(size); err != nil {
			return nil, off, err
		}
		var v uint64
		for _, b := range data[off : off+size] {
			v = v<<8 | uint64(b)
		}
		return v, off + size, nil
	case 7: // map
		m := make(map[string]any, size)
		for i := 0; i < size; i++ {
			kv, next, err := decode(data, off, dataBase)
			if err != nil {
				return nil, off, err
			}
			off = next
			key, ok := kv.(string)
			if !ok {
				return nil, off, fmt.Errorf("map key is %T, want string", kv)
			}
			v, next, err := decode(data, off, dataBase)
			if err != nil {
				return nil, off, err
			}
			off = next
			m[key] = v
		}
		return m, off, nil
	case 8: // int32
		if err := need(size); err != nil {
			return nil, off, err
		}
		var v int32
		for _, b := range data[off : off+size] {
			v = v<<8 | int32(b)
		}
		if size > 0 && size < 4 && data[off]&0x80 != 0 {
			v |= -1 << (uint(size) * 8)
		}
		return v, off + size, nil
	case 10: // uint128
		if err := need(size); err != nil {
			return nil, off, err
		}
		return new(big.Int).SetBytes(data[off : off+size]), off + size, nil
	case 11: // array
		arr := make([]any, 0, size)
		for i := 0; i < size; i++ {
			v, next, err := decode(data, off, dataBase)
			if err != nil {
				return nil, off, err
			}
			off = next
			arr = append(arr, v)
		}
		return arr, off, nil
	case 14: // boolean，size 即值
		return size != 0, off, nil
	case 15: // float
		if err := need(size); err != nil {
			return nil, off, err
		}
		var buf [4]byte
		copy(buf[4-size:], data[off:off+size])
		return math.Float32frombits(binary.BigEndian.Uint32(buf[:])), off + size, nil
	default:
		return nil, off, fmt.Errorf("unsupported data type %d", typ)
	}
}
