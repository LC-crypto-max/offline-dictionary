package dict

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unsafe"
)

// Stats 记录一次词库加载或离线编译的统计信息。
type Stats struct {
	LinesParsed   int // 成功解析的基线词条行数
	Headwords     int // 索引词头总数（含简繁）
	SkippedLines  int // 跳过的格式异常行数
	CustomRecords int // 启动时重放的自定义增量记录数
	SourcesLoaded int // 实际加载的静态基线词库数量
}

// TextSpan 描述字符串在 BaseIndex 连续字节池中的区间（8 字节，无指针，Go GC 标记为 noscan）。
type TextSpan struct {
	Offset uint32
	Length uint32
}

// MeaningSpan 表示某词头在扁平释义区间池中的切片区间（8 字节，无指针）。
type MeaningSpan struct {
	Offset uint32
	Length uint32
}

// BaseIndex 是启动时构建或从 .odict 直接装载的不可变紧凑词典索引。
// 所有字符串字节集中在单块 arena 中，释义偏移表采用无指针 []TextSpan 存储，大幅降低内存与 GC 扫描开销。
type BaseIndex struct {
	arena        string
	meaningSpans []TextSpan
	entries      map[string]MeaningSpan
}

var emptyStrings = []string{}

// NewBaseIndex 使用已构建完成的 arena、释义区间表和词头索引表组装只读 BaseIndex。
func NewBaseIndex(arena string, meaningSpans []TextSpan, entries map[string]MeaningSpan) *BaseIndex {
	if entries == nil {
		entries = make(map[string]MeaningSpan)
	}
	return &BaseIndex{
		arena:        arena,
		meaningSpans: meaningSpans,
		entries:      entries,
	}
}

// Arena 返回只读连续字符串字节池（供二进制编解码器使用）。
func (bi *BaseIndex) Arena() string {
	if bi == nil {
		return ""
	}
	return bi.arena
}

// MeaningSpans 返回只读扁平释义区间表（供二进制编解码器使用，调用方不得修改）。
func (bi *BaseIndex) MeaningSpans() []TextSpan {
	if bi == nil {
		return nil
	}
	return bi.meaningSpans
}

// Entries 返回词头索引表（供二进制编解码器使用，调用方不得修改）。
func (bi *BaseIndex) Entries() map[string]MeaningSpan {
	if bi == nil {
		return nil
	}
	return bi.entries
}

// Has 判断基线索引中是否存在指定词头。
func (bi *BaseIndex) Has(word string) bool {
	if bi == nil {
		return false
	}
	_, ok := bi.entries[word]
	return ok
}

// Find 查询词头对应的全部释义，返回切片视图。
func (bi *BaseIndex) Find(word string) ([]string, bool) {
	if bi == nil {
		return nil, false
	}
	span, ok := bi.entries[word]
	if !ok {
		return nil, false
	}
	if span.Length == 0 {
		return emptyStrings, true
	}
	end := span.Offset + span.Length
	spans := bi.meaningSpans[span.Offset:end]
	out := make([]string, len(spans))
	for i, ts := range spans {
		out[i] = bi.arena[ts.Offset : ts.Offset+ts.Length]
	}
	return out, true
}

// Visit 以零分配方式遍历基线中某词头的全部释义。
func (bi *BaseIndex) Visit(word string, fn func(string)) bool {
	if bi == nil {
		return false
	}
	span, ok := bi.entries[word]
	if !ok {
		return false
	}
	if span.Length == 0 {
		return true
	}
	end := span.Offset + span.Length
	for _, ts := range bi.meaningSpans[span.Offset:end] {
		fn(bi.arena[ts.Offset : ts.Offset+ts.Length])
	}
	return true
}

// Size 返回基线索引中的唯一词头数量。
func (bi *BaseIndex) Size() int {
	if bi == nil {
		return 0
	}
	return len(bi.entries)
}

// MeaningCount 返回基线索引中去重共享后的释义区间总数。
func (bi *BaseIndex) MeaningCount() int {
	if bi == nil {
		return 0
	}
	return len(bi.meaningSpans)
}

// Builder 仅在解析文本或合并多词库阶段使用，收集完成后通过 Compact() 转为紧凑只读的 BaseIndex。
type Builder struct {
	entries     map[string][]string
	tradToSimp  map[string]string
	maxMeanings int
}

// NewBuilder 创建一个词典构建器；maxMeanings <= 0 表示不限制单条词头的释义数。
func NewBuilder(estimatedHeadwords, maxMeanings int) *Builder {
	if estimatedHeadwords < 0 {
		estimatedHeadwords = 0
	}
	if maxMeanings < 0 {
		maxMeanings = 0
	}
	return &Builder{
		entries:     make(map[string][]string, estimatedHeadwords),
		tradToSimp:  make(map[string]string, estimatedHeadwords/2),
		maxMeanings: maxMeanings,
	}
}

// Add 向构建器写入或追加词头释义，自动去首尾空白、去重并遵守 maxMeanings 上限。
func (b *Builder) Add(word string, newMeanings ...string) {
	word = strings.TrimSpace(word)
	if word == "" {
		return
	}

	list, ok := b.entries[word]
	if !ok {
		capHint := len(newMeanings)
		if b.maxMeanings > 0 && capHint > b.maxMeanings {
			capHint = b.maxMeanings
		}
		list = make([]string, 0, capHint)
	}
	if b.maxMeanings > 0 && len(list) >= b.maxMeanings {
		return
	}

	for _, m := range newMeanings {
		m = strings.TrimSpace(m)
		if m == "" || slices.Contains(list, m) {
			continue
		}
		list = append(list, m)
		if b.maxMeanings > 0 && len(list) >= b.maxMeanings {
			break
		}
	}
	b.entries[word] = list
}

// RecordAliasHint 记录繁简/异体共享提示，使 Compact 在释义一致时复用同一 MeaningSpan。
func (b *Builder) RecordAliasHint(alias, canonical string) {
	alias = strings.TrimSpace(alias)
	canonical = strings.TrimSpace(canonical)
	if alias != "" && canonical != "" && alias != canonical {
		if _, exists := b.tradToSimp[alias]; !exists {
			b.tradToSimp[alias] = canonical
		}
	}
}

// AddFromBase 将已有 BaseIndex（如预编译 .odict）合并进构建器，并保留原共享释义提示。
func (b *Builder) AddFromBase(bi *BaseIndex) int {
	if bi == nil {
		return 0
	}
	firstBySpan := make(map[MeaningSpan]string, len(bi.entries)/2)
	addedEntries := 0
	for word, span := range bi.entries {
		if span.Length == 0 {
			b.Add(word)
			addedEntries++
			continue
		}
		end := span.Offset + span.Length
		spans := bi.meaningSpans[span.Offset:end]
		meanings := make([]string, len(spans))
		for i, ts := range spans {
			meanings[i] = bi.arena[ts.Offset : ts.Offset+ts.Length]
		}
		b.Add(word, meanings...)
		if firstWord, seen := firstBySpan[span]; seen {
			b.RecordAliasHint(word, firstWord)
		} else {
			firstBySpan[span] = word
		}
		addedEntries++
	}
	return addedEntries
}

// Compact 将临时构建表打包成单块字节 arena + 无指针 TextSpan 释义池 + 无指针 MeaningSpan 索引。
func (b *Builder) Compact() (*BaseIndex, error) {
	sharedAlias := make(map[string]string, len(b.tradToSimp))
	for alias, canonical := range b.tradToSimp {
		aliasList, okA := b.entries[alias]
		canonList, okC := b.entries[canonical]
		if okA && okC && slices.Equal(aliasList, canonList) {
			sharedAlias[alias] = canonical
		}
	}

	var totalBytes uint64
	var totalMeanings uint64
	for word, list := range b.entries {
		totalBytes += uint64(len(word))
		if _, isShared := sharedAlias[word]; !isShared {
			totalMeanings += uint64(len(list))
			for _, m := range list {
				totalBytes += uint64(len(m))
			}
		}
	}
	if totalBytes > math.MaxUint32 {
		return nil, fmt.Errorf("词库文本总量过大（%d 字节），超出 4GB 索引上限", totalBytes)
	}
	if totalMeanings > math.MaxUint32 {
		return nil, fmt.Errorf("释义总数过大（%d 条），超出索引上限", totalMeanings)
	}

	buf := make([]byte, 0, int(totalBytes))
	appendText := func(s string) TextSpan {
		start := uint32(len(buf))
		buf = append(buf, s...)
		return TextSpan{Offset: start, Length: uint32(len(s))}
	}

	type rawKeySpan struct {
		key  TextSpan
		span MeaningSpan
	}

	meaningSpans := make([]TextSpan, 0, int(totalMeanings))
	primarySpans := make(map[string]MeaningSpan, len(b.entries)-len(sharedAlias))
	keyRecords := make([]rawKeySpan, 0, len(b.entries))

	for word, list := range b.entries {
		if _, isShared := sharedAlias[word]; isShared {
			continue
		}
		ks := appendText(word)
		offset := uint32(len(meaningSpans))
		for _, m := range list {
			meaningSpans = append(meaningSpans, appendText(m))
		}
		sp := MeaningSpan{Offset: offset, Length: uint32(len(list))}
		primarySpans[word] = sp
		keyRecords = append(keyRecords, rawKeySpan{key: ks, span: sp})
	}

	for alias, canonical := range sharedAlias {
		ks := appendText(alias)
		keyRecords = append(keyRecords, rawKeySpan{
			key:  ks,
			span: primarySpans[canonical],
		})
	}

	var arena string
	if len(buf) > 0 {
		arena = unsafe.String(unsafe.SliceData(buf), len(buf))
	}

	entries := make(map[string]MeaningSpan, len(keyRecords))
	for _, rec := range keyRecords {
		key := arena[rec.key.Offset : rec.key.Offset+rec.key.Length]
		entries[key] = rec.span
	}

	return &BaseIndex{
		arena:        arena,
		meaningSpans: meaningSpans,
		entries:      entries,
	}, nil
}

// CleanMeanings 去除释义切片中的首尾空白、空项与重复项，保持原有顺序。
func CleanMeanings(raw []string) []string {
	cleaned := make([]string, 0, len(raw))
	for _, item := range raw {
		s := strings.TrimSpace(item)
		if s == "" || slices.Contains(cleaned, s) {
			continue
		}
		cleaned = append(cleaned, s)
	}
	return cleaned
}
