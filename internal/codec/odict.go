package codec

import (
	"bufio"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

const (
	odictMagic      = "ODIC"
	odictVersion    = uint16(1)
	odictHeaderSize = 48

	// 防止损坏或恶意构造的 .odict 文件头声明超大长度导致 OOM 崩溃
	maxODictArenaBytes = 1 << 30 // 1 GiB
	maxODictEntries    = 20_000_000
	maxODictMeanings   = 100_000_000
)

// HeaderInfo 描述预编译 .odict(.gz) 文件头的元信息（供 inspect 子命令查看）。
type HeaderInfo struct {
	Version       uint16
	Headwords     uint32
	Meanings      uint32
	ArenaBytes    uint64
	LinesParsed   uint64
	SourcesLoaded uint32
	PayloadCRC32  uint32
	Compressed    bool
	FileSizeBytes int64
}

type odictEntryRec struct {
	key        string
	keyOffset  uint32
	keyLen     uint32
	spanOffset uint32
	spanLen    uint32
}

// Write 将紧凑 BaseIndex 序列化为确定性二进制格式（带 IEEE CRC32 校验）。
// 二进制布局（Little-Endian）：
//   - [0..48)  固定头：Magic("ODIC") / Version(1) / Flags(0) / EntryCount / MeaningCount / ArenaSize / LinesParsed / SourceCount / PayloadCRC32 / Reserved
//   - Arena    原始 UTF-8 字符串连续字节块
//   - Meanings MeaningCount * 8 字节 (offset uint32, length uint32)
//   - Entries  EntryCount * 16 字节 (keyOffset uint32, keyLen uint32, spanOffset uint32, spanLen uint32)
func Write(w io.Writer, bi *dict.BaseIndex, stats dict.Stats) error {
	if bi == nil {
		return errors.New("baseIndex is nil")
	}
	arena := bi.Arena()
	meaningSpans := bi.MeaningSpans()
	entries := bi.Entries()

	if uint64(len(arena)) > math.MaxUint32 {
		return fmt.Errorf("arena 过大（%d 字节），超出 .odict v1 上限", len(arena))
	}
	if uint64(len(meaningSpans)) > math.MaxUint32 || uint64(len(entries)) > math.MaxUint32 {
		return errors.New("词头或释义数量超出 .odict v1 上限")
	}

	var arenaBase, arenaEnd uintptr
	if len(arena) > 0 {
		arenaBase = uintptr(unsafe.Pointer(unsafe.StringData(arena)))
		arenaEnd = arenaBase + uintptr(len(arena))
	}

	records := make([]odictEntryRec, 0, len(entries))
	for key, sp := range entries {
		if len(key) == 0 {
			continue
		}
		kPtr := uintptr(unsafe.Pointer(unsafe.StringData(key)))
		if kPtr < arenaBase || kPtr+uintptr(len(key)) > arenaEnd {
			return fmt.Errorf("内部错误: 词头 %q 不在 BaseIndex.arena 中，无法序列化", key)
		}
		off := uint32(kPtr - arenaBase)
		if arena[off:off+uint32(len(key))] != key {
			return fmt.Errorf("内部错误: 词头 %q 偏移校验不一致", key)
		}
		records = append(records, odictEntryRec{
			key:        key,
			keyOffset:  off,
			keyLen:     uint32(len(key)),
			spanOffset: sp.Offset,
			spanLen:    sp.Length,
		})
	}

	// 按词头字典序排序，确保构建产物确定可复现，并提升 gzip 压缩率。
	slices.SortFunc(records, func(a, b odictEntryRec) int {
		return strings.Compare(a.key, b.key)
	})

	hasher := crc32.NewIEEE()
	if len(arena) > 0 {
		_, _ = io.WriteString(hasher, arena)
	}

	const chunkBytes = 64 * 1024
	scratch := make([]byte, chunkBytes)

	writeSpans := func(dst io.Writer) error {
		pos := 0
		for _, ts := range meaningSpans {
			if pos+8 > len(scratch) {
				if _, err := dst.Write(scratch[:pos]); err != nil {
					return err
				}
				pos = 0
			}
			binary.LittleEndian.PutUint32(scratch[pos:pos+4], ts.Offset)
			binary.LittleEndian.PutUint32(scratch[pos+4:pos+8], ts.Length)
			pos += 8
		}
		if pos > 0 {
			if _, err := dst.Write(scratch[:pos]); err != nil {
				return err
			}
		}
		return nil
	}

	writeEntries := func(dst io.Writer) error {
		pos := 0
		for _, rec := range records {
			if pos+16 > len(scratch) {
				if _, err := dst.Write(scratch[:pos]); err != nil {
					return err
				}
				pos = 0
			}
			binary.LittleEndian.PutUint32(scratch[pos:pos+4], rec.keyOffset)
			binary.LittleEndian.PutUint32(scratch[pos+4:pos+8], rec.keyLen)
			binary.LittleEndian.PutUint32(scratch[pos+8:pos+12], rec.spanOffset)
			binary.LittleEndian.PutUint32(scratch[pos+12:pos+16], rec.spanLen)
			pos += 16
		}
		if pos > 0 {
			if _, err := dst.Write(scratch[:pos]); err != nil {
				return err
			}
		}
		return nil
	}

	_ = writeSpans(hasher)
	_ = writeEntries(hasher)
	payloadCRC := hasher.Sum32()

	sourcesCount := stats.SourcesLoaded
	if sourcesCount <= 0 {
		sourcesCount = 1
	}

	var hdr [odictHeaderSize]byte
	copy(hdr[0:4], odictMagic)
	binary.LittleEndian.PutUint16(hdr[4:6], odictVersion)
	binary.LittleEndian.PutUint16(hdr[6:8], 0)
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(len(records)))
	binary.LittleEndian.PutUint32(hdr[12:16], uint32(len(meaningSpans)))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(len(arena)))
	binary.LittleEndian.PutUint64(hdr[24:32], uint64(max(0, stats.LinesParsed)))
	binary.LittleEndian.PutUint32(hdr[32:36], uint32(sourcesCount))
	binary.LittleEndian.PutUint32(hdr[36:40], payloadCRC)
	binary.LittleEndian.PutUint64(hdr[40:48], 0)

	bw := bufio.NewWriterSize(w, 64*1024)
	if _, err := bw.Write(hdr[:]); err != nil {
		return err
	}
	if len(arena) > 0 {
		if _, err := bw.WriteString(arena); err != nil {
			return err
		}
	}
	if err := writeSpans(bw); err != nil {
		return err
	}
	if err := writeEntries(bw); err != nil {
		return err
	}
	return bw.Flush()
}

// Read 直接从二进制流反序列化出 BaseIndex，跳过临时 Builder，峰值内存接近常驻内存。
func Read(r io.Reader) (*dict.BaseIndex, dict.Stats, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var hdr [odictHeaderSize]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, dict.Stats{}, fmt.Errorf("读取 .odict 文件头失败: %w", err)
	}
	if string(hdr[0:4]) != odictMagic {
		return nil, dict.Stats{}, fmt.Errorf("非法的 .odict 文件头标识: %q", string(hdr[0:4]))
	}
	version := binary.LittleEndian.Uint16(hdr[4:6])
	if version != odictVersion {
		return nil, dict.Stats{}, fmt.Errorf("不支持的 .odict 版本: %d（当前支持 v%d）", version, odictVersion)
	}

	entryCount := binary.LittleEndian.Uint32(hdr[8:12])
	meaningCount := binary.LittleEndian.Uint32(hdr[12:16])
	arenaSize := binary.LittleEndian.Uint64(hdr[16:24])
	linesParsed := binary.LittleEndian.Uint64(hdr[24:32])
	sourcesCount := binary.LittleEndian.Uint32(hdr[32:36])
	expectedCRC := binary.LittleEndian.Uint32(hdr[36:40])

	if arenaSize > maxODictArenaBytes {
		return nil, dict.Stats{}, fmt.Errorf(".odict arena 体积超出安全上限: %d 字节（上限 %d）", arenaSize, maxODictArenaBytes)
	}
	if entryCount > maxODictEntries {
		return nil, dict.Stats{}, fmt.Errorf(".odict 词头数量超出安全上限: %d（上限 %d）", entryCount, maxODictEntries)
	}
	if meaningCount > maxODictMeanings {
		return nil, dict.Stats{}, fmt.Errorf(".odict 释义数量超出安全上限: %d（上限 %d）", meaningCount, maxODictMeanings)
	}

	hasher := crc32.NewIEEE()
	tr := io.TeeReader(br, hasher)

	var arena string
	if arenaSize > 0 {
		arenaBuf := make([]byte, int(arenaSize))
		if _, err := io.ReadFull(tr, arenaBuf); err != nil {
			return nil, dict.Stats{}, fmt.Errorf("读取 .odict arena 数据失败: %w", err)
		}
		arena = unsafe.String(unsafe.SliceData(arenaBuf), len(arenaBuf))
	}

	meaningSpans := make([]dict.TextSpan, int(meaningCount))
	const spanBatch = 8192
	spanBuf := make([]byte, spanBatch*8)
	for i := uint32(0); i < meaningCount; {
		n := meaningCount - i
		if n > spanBatch {
			n = spanBatch
		}
		chunk := spanBuf[:n*8]
		if _, err := io.ReadFull(tr, chunk); err != nil {
			return nil, dict.Stats{}, fmt.Errorf("读取 .odict 释义偏移表失败: %w", err)
		}
		for j := uint32(0); j < n; j++ {
			baseOff := j * 8
			off := binary.LittleEndian.Uint32(chunk[baseOff : baseOff+4])
			ln := binary.LittleEndian.Uint32(chunk[baseOff+4 : baseOff+8])
			if uint64(off)+uint64(ln) > arenaSize {
				return nil, dict.Stats{}, fmt.Errorf(".odict 释义偏移越界: index=%d off=%d len=%d arena=%d", i+j, off, ln, arenaSize)
			}
			meaningSpans[i+j] = dict.TextSpan{Offset: off, Length: ln}
		}
		i += n
	}

	entries := make(map[string]dict.MeaningSpan, int(entryCount))
	sortedKeys := make([]dict.TextSpan, 0, int(entryCount))
	keysSorted := true
	var prevKey string

	const entryBatch = 4096
	entryBuf := make([]byte, entryBatch*16)
	for i := uint32(0); i < entryCount; {
		n := entryCount - i
		if n > entryBatch {
			n = entryBatch
		}
		chunk := entryBuf[:n*16]
		if _, err := io.ReadFull(tr, chunk); err != nil {
			return nil, dict.Stats{}, fmt.Errorf("读取 .odict 词头索引表失败: %w", err)
		}
		for j := uint32(0); j < n; j++ {
			baseOff := j * 16
			kOff := binary.LittleEndian.Uint32(chunk[baseOff : baseOff+4])
			kLen := binary.LittleEndian.Uint32(chunk[baseOff+4 : baseOff+8])
			sOff := binary.LittleEndian.Uint32(chunk[baseOff+8 : baseOff+12])
			sLen := binary.LittleEndian.Uint32(chunk[baseOff+12 : baseOff+16])
			if uint64(kOff)+uint64(kLen) > arenaSize {
				return nil, dict.Stats{}, fmt.Errorf(".odict 词头偏移越界: index=%d off=%d len=%d", i+j, kOff, kLen)
			}
			if uint64(sOff)+uint64(sLen) > uint64(meaningCount) {
				return nil, dict.Stats{}, fmt.Errorf(".odict 释义区间越界: index=%d spanOff=%d spanLen=%d", i+j, sOff, sLen)
			}
			key := arena[kOff : kOff+kLen]
			entries[key] = dict.MeaningSpan{Offset: sOff, Length: sLen}
			if keysSorted && len(sortedKeys) > 0 && strings.Compare(prevKey, key) > 0 {
				keysSorted = false
			}
			prevKey = key
			sortedKeys = append(sortedKeys, dict.TextSpan{Offset: kOff, Length: kLen})
		}
		i += n
	}

	if gotCRC := hasher.Sum32(); gotCRC != expectedCRC {
		return nil, dict.Stats{}, fmt.Errorf(".odict 校验和不匹配: got=0x%08x want=0x%08x（文件可能损坏）", gotCRC, expectedCRC)
	}

	if !keysSorted {
		slices.SortFunc(sortedKeys, func(a, b dict.TextSpan) int {
			return strings.Compare(arena[a.Offset:a.Offset+a.Length], arena[b.Offset:b.Offset+b.Length])
		})
	}

	bi := dict.NewBaseIndexWithSortedKeys(arena, meaningSpans, sortedKeys, entries)
	stats := dict.Stats{
		LinesParsed:   int(linesParsed),
		Headwords:     len(entries),
		SourcesLoaded: max(1, int(sourcesCount)),
	}
	return bi, stats, nil
}

// SaveFile 将 BaseIndex 原子落盘为 .odict（若路径以 .gz 结尾则自动 gzip 压缩）。
func SaveFile(path string, bi *dict.BaseIndex, stats dict.Stats) (int64, error) {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, fmt.Errorf("创建输出目录 %q 失败: %w", dir, err)
		}
	}

	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, fmt.Errorf("创建临时输出文件 %q 失败: %w", tmpPath, err)
	}

	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	if strings.HasSuffix(strings.ToLower(path), ".gz") {
		gw, gErr := gzip.NewWriterLevel(f, gzip.BestCompression)
		if gErr != nil {
			cleanup()
			return 0, gErr
		}
		if err := Write(gw, bi, stats); err != nil {
			_ = gw.Close()
			cleanup()
			return 0, err
		}
		if err := gw.Close(); err != nil {
			cleanup()
			return 0, err
		}
	} else {
		if err := Write(f, bi, stats); err != nil {
			cleanup()
			return 0, err
		}
	}

	if err := f.Sync(); err != nil {
		cleanup()
		return 0, err
	}
	info, err := f.Stat()
	if err != nil {
		cleanup()
		return 0, err
	}
	size := info.Size()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return 0, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return 0, fmt.Errorf("写入目标文件 %q 失败: %w", path, err)
	}
	return size, nil
}

// LoadFile 读取 .odict 或 .odict.gz 文件并直接构建 BaseIndex。
func LoadFile(path string) (*dict.BaseIndex, dict.Stats, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, dict.Stats{}, fmt.Errorf("打开预编译词库 %q 失败: %w", path, err)
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64*1024)
	var r io.Reader = br
	if magic, pErr := br.Peek(2); pErr == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		gr, gErr := gzip.NewReader(br)
		if gErr != nil {
			return nil, dict.Stats{}, fmt.Errorf("解压预编译词库 %q 失败: %w", path, gErr)
		}
		defer gr.Close()
		r = gr
	}

	return Read(r)
}

// InspectFile 校验并读取 .odict / .odict.gz 文件头与完整 CRC32 完整性，返回摘要信息。
func InspectFile(path string) (HeaderInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return HeaderInfo{}, fmt.Errorf("打开预编译词库 %q 失败: %w", path, err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return HeaderInfo{}, err
	}

	br := bufio.NewReaderSize(f, 64*1024)
	var r io.Reader = br
	compressed := false
	if magic, pErr := br.Peek(2); pErr == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		compressed = true
		gr, gErr := gzip.NewReader(br)
		if gErr != nil {
			return HeaderInfo{}, fmt.Errorf("解压预编译词库 %q 失败: %w", path, gErr)
		}
		defer gr.Close()
		r = gr
	}

	var hdr [odictHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return HeaderInfo{}, fmt.Errorf("读取 .odict 文件头失败: %w", err)
	}
	if string(hdr[0:4]) != odictMagic {
		return HeaderInfo{}, fmt.Errorf("非法的 .odict 文件头标识: %q", string(hdr[0:4]))
	}
	version := binary.LittleEndian.Uint16(hdr[4:6])
	if version != odictVersion {
		return HeaderInfo{}, fmt.Errorf("不支持的 .odict 版本: %d（当前支持 v%d）", version, odictVersion)
	}

	info := HeaderInfo{
		Version:       version,
		Headwords:     binary.LittleEndian.Uint32(hdr[8:12]),
		Meanings:      binary.LittleEndian.Uint32(hdr[12:16]),
		ArenaBytes:    binary.LittleEndian.Uint64(hdr[16:24]),
		LinesParsed:   binary.LittleEndian.Uint64(hdr[24:32]),
		SourcesLoaded: binary.LittleEndian.Uint32(hdr[32:36]),
		PayloadCRC32:  binary.LittleEndian.Uint32(hdr[36:40]),
		Compressed:    compressed,
		FileSizeBytes: st.Size(),
	}

	// 流式校验完整 payload CRC32（无需把整个词库装进内存）
	hasher := crc32.NewIEEE()
	if _, err := io.Copy(hasher, r); err != nil {
		return HeaderInfo{}, fmt.Errorf("校验 .odict 数据流失败: %w", err)
	}
	if got := hasher.Sum32(); got != info.PayloadCRC32 {
		return HeaderInfo{}, fmt.Errorf(".odict 校验和不匹配: got=0x%08x want=0x%08x（文件可能损坏）", got, info.PayloadCRC32)
	}
	return info, nil
}

// IsODictPath 判断路径是否为 .odict 或 .odict.gz 文件。
func IsODictPath(path string) bool {
	lower := strings.ToLower(strings.TrimSpace(path))
	return strings.HasSuffix(lower, ".odict") || strings.HasSuffix(lower, ".odict.gz")
}
