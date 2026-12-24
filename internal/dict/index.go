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
// 每个词头的释义区间已按离线综合相关性得分降序排列，索引 0 即为最可能释义。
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

// Find 查询词头对应的全部释义（已按相关性降序排列）。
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
	return bi.VisitLimit(word, 0, fn)
}

// VisitLimit 以零分配方式按排序顺遍历基线中某词头的前 limit 条释义（limit <= 0 表示全部）。
func (bi *BaseIndex) VisitLimit(word string, limit int, fn func(string)) bool {
	if bi == nil {
		return false
	}
	span, ok := bi.entries[word]
	if !ok {
		return false
	}
	n := int(span.Length)
	if n == 0 {
		return true
	}
	if limit > 0 && n > limit {
		n = limit
	}
	end := span.Offset + uint32(n)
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

// Builder 仅在解析文本或合并多词库阶段使用，收集完毕后通过 Compact() 过滤噪音、综合打分排序并打包为 BaseIndex。
type Builder struct {
	entries       map[string][]*meaningCandidate
	tradToSimp    map[string]string
	maxMeanings   int
	curSourceIdx  int
	curSourceKind SourceKind
	nextOrder     int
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
		entries:       make(map[string][]*meaningCandidate, estimatedHeadwords),
		tradToSimp:    make(map[string]string, estimatedHeadwords/2),
		maxMeanings:   maxMeanings,
		curSourceIdx:  0,
		curSourceKind: SourceDefault,
	}
}

// SetSource 切换当前正在写入的词库来源索引与类型，用于多源共识投票与权威加权。
func (b *Builder) SetSource(sourceIdx int, kind SourceKind) {
	if sourceIdx < 0 {
		sourceIdx = 0
	}
	b.curSourceIdx = sourceIdx
	b.curSourceKind = kind
}

// Add 向构建器写入或追加词头释义，记录来源投票与原始序次，待 Compact() 统一去噪与相关性打分排序。
func (b *Builder) Add(word string, newMeanings ...string) {
	word = strings.TrimSpace(word)
	if word == "" {
		return
	}

	cands := b.entries[word]
	srcBit := uint64(1) << (uint(b.curSourceIdx) & 63)
	// 同类别来源中，排在前面的文件获得轻微顺序加权
	orderBonus := 0
	if b.curSourceIdx < 8 {
		orderBonus = 8 - b.curSourceIdx
	}
	srcBonus := sourceBaseBonus(b.curSourceKind) + orderBonus

	for _, raw := range newMeanings {
		m := strings.TrimSpace(stripInlineClassifier(raw))
		if m == "" {
			continue
		}
		exact := normalizeExactKey(m)
		var existing *meaningCandidate
		for _, c := range cands {
			if c.exactKey == exact {
				existing = c
				break
			}
		}
		if existing != nil {
			if existing.sourceMask&srcBit == 0 {
				existing.sourceMask |= srcBit
				existing.voteCount++
			}
			if srcBonus > existing.bestSrcBonus {
				existing.bestSrcBonus = srcBonus
				existing.text = m
			}
			continue
		}

		b.nextOrder++
		cands = append(cands, &meaningCandidate{
			text:         m,
			exactKey:     exact,
			coreKey:      normalizeCoreKey(m),
			sourceMask:   srcBit,
			voteCount:    1,
			bestSrcBonus: srcBonus,
			firstOrder:   b.nextOrder,
			isMetadata:   isNoiseMetadata(m),
		})
	}
	b.entries[word] = cands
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

// Compact 对每个词头的候选释义执行去噪过滤与离线打分排序，随后打包成紧凑只读的 BaseIndex。
func (b *Builder) Compact() (*BaseIndex, error) {
	ranked := make(map[string][]string, len(b.entries))
	for word, cands := range b.entries {
		ranked[word] = rankAndFilterCandidates(cands, b.maxMeanings)
	}

	sharedAlias := make(map[string]string, len(b.tradToSimp))
	for alias, canonical := range b.tradToSimp {
		aliasList, okA := ranked[alias]
		canonList, okC := ranked[canonical]
		if okA && okC && slices.Equal(aliasList, canonList) {
			sharedAlias[alias] = canonical
		}
	}

	var totalBytes uint64
	var totalMeanings uint64
	for word, list := range ranked {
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
	primarySpans := make(map[string]MeaningSpan, len(ranked)-len(sharedAlias))
	keyRecords := make([]rawKeySpan, 0, len(ranked))

	for word, list := range ranked {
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
