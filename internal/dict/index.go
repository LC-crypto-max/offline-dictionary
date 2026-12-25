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
// 所有字符串字节集中在单块 arena 中，释义偏移表与有序词头偏移表均采用无指针 []TextSpan 存储（Go GC 标记为 noscan）。
// 每个词头的释义区间已按离线综合相关性得分降序排列，索引 0 即为最可能释义。
type BaseIndex struct {
	arena        string
	meaningSpans []TextSpan
	sortedKeys   []TextSpan // 按 UTF-8 字节序排列的词头区间，支持 O(log N) 前缀补全且零指针
	entries      map[string]MeaningSpan
}

var emptyStrings = []string{}

// NewBaseIndex 使用已构建完成的 arena、释义区间表和词头索引表组装只读 BaseIndex。
func NewBaseIndex(arena string, meaningSpans []TextSpan, entries map[string]MeaningSpan) *BaseIndex {
	return NewBaseIndexWithSortedKeys(arena, meaningSpans, nil, entries)
}

// NewBaseIndexWithSortedKeys 允许调用方（如 Compact / .odict 反序列化）直接传入已按字典序排好的词头偏移表，避免二次排序。
func NewBaseIndexWithSortedKeys(arena string, meaningSpans []TextSpan, sortedKeys []TextSpan, entries map[string]MeaningSpan) *BaseIndex {
	if entries == nil {
		entries = make(map[string]MeaningSpan)
	}
	if len(sortedKeys) == 0 && len(entries) > 0 && len(arena) > 0 {
		sortedKeys = buildSortedKeySpans(arena, entries)
	}
	return &BaseIndex{
		arena:        arena,
		meaningSpans: meaningSpans,
		sortedKeys:   sortedKeys,
		entries:      entries,
	}
}

func buildSortedKeySpans(arena string, entries map[string]MeaningSpan) []TextSpan {
	arenaBase := uintptr(unsafe.Pointer(unsafe.StringData(arena)))
	arenaEnd := arenaBase + uintptr(len(arena))
	spans := make([]TextSpan, 0, len(entries))
	for k := range entries {
		if len(k) == 0 {
			continue
		}
		kPtr := uintptr(unsafe.Pointer(unsafe.StringData(k)))
		if kPtr < arenaBase || kPtr+uintptr(len(k)) > arenaEnd {
			return nil
		}
		spans = append(spans, TextSpan{
			Offset: uint32(kPtr - arenaBase),
			Length: uint32(len(k)),
		})
	}
	slices.SortFunc(spans, func(a, b TextSpan) int {
		ka := arena[a.Offset : a.Offset+a.Length]
		kb := arena[b.Offset : b.Offset+b.Length]
		return strings.Compare(ka, kb)
	})
	return spans
}

// PrefixWords 使用 O(log N) 二分查找返回以 prefix 开头的前 limit 个词头（0 额外 Trie 内存与 GC 指针）。
func (bi *BaseIndex) PrefixWords(prefix string, limit int) []string {
	if bi == nil || prefix == "" || limit <= 0 || len(bi.sortedKeys) == 0 {
		return nil
	}
	idx, _ := slices.BinarySearchFunc(bi.sortedKeys, prefix, func(ts TextSpan, target string) int {
		k := bi.arena[ts.Offset : ts.Offset+ts.Length]
		return strings.Compare(k, target)
	})
	out := make([]string, 0, min(limit, 16))
	for i := idx; i < len(bi.sortedKeys) && len(out) < limit; i++ {
		ts := bi.sortedKeys[i]
		k := bi.arena[ts.Offset : ts.Offset+ts.Length]
		if !strings.HasPrefix(k, prefix) {
			break
		}
		out = append(out, k)
	}
	return out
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
	aliasCapacity int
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
		aliasCapacity: estimatedHeadwords / 2,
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
			existing.sources.add(b.curSourceIdx)
			if srcBonus > existing.bestSrcBonus {
				existing.bestSrcBonus = srcBonus
				existing.text = m
			}
			continue
		}

		b.nextOrder++
		candidate := &meaningCandidate{
			text:         m,
			exactKey:     exact,
			coreKey:      normalizeCoreKey(m),
			bestSrcBonus: srcBonus,
			firstOrder:   b.nextOrder,
			isMetadata:   isNoiseMetadata(m),
		}
		candidate.sources.add(b.curSourceIdx)
		cands = append(cands, candidate)
	}
	if len(cands) > 0 {
		b.entries[word] = cands
	}
}

// RecordAliasHint 记录繁简/异体共享提示，使 Compact 在释义一致时复用同一 MeaningSpan。
func (b *Builder) RecordAliasHint(alias, canonical string) {
	alias = strings.TrimSpace(alias)
	canonical = strings.TrimSpace(canonical)
	if alias != "" && canonical != "" && alias != canonical {
		// 单语或简繁同形的输入无需预分配整张别名表。
		if b.tradToSimp == nil {
			b.tradToSimp = make(map[string]string, b.aliasCapacity)
		}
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
	// 固定共享区间的首个代表词，防止多源合并受 map 遍历顺序影响。
	for _, word := range sortedWords(bi.entries) {
		span := bi.entries[word]
		if span.Length == 0 {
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

func sortedWords[V any](entries map[string]V) []string {
	words := make([]string, 0, len(entries))
	for word := range entries {
		words = append(words, word)
	}
	slices.Sort(words)
	return words
}

// aliasRoots 只合并排序后逐项相同的别名，按字典序最小的词头代表整组。
// 用并查集处理链和环，保证每个别名都直接指向实际写入的区间。
func (b *Builder) aliasRoots(words []string, ranked [][]string) []int {
	parent := make([]int, len(words))
	for i := range parent {
		parent[i] = i
	}
	root := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for i, word := range words {
		target, ok := b.tradToSimp[word]
		if !ok {
			continue
		}
		j, found := slices.BinarySearch(words, target)
		if !found || !slices.Equal(ranked[i], ranked[j]) {
			continue
		}
		left, right := root(i), root(j)
		parent[max(left, right)] = min(left, right)
	}
	for i := range parent {
		parent[i] = root(i)
	}
	return parent
}

// Compact 按固定词序分配偏移。临时表按相同下标对齐，避免构建多份词头 map。
func (b *Builder) Compact() (*BaseIndex, error) {
	words := sortedWords(b.entries)
	ranked := make([][]string, len(words))
	for i, word := range words {
		ranked[i] = rankAndFilterCandidates(b.entries[word], b.maxMeanings)
	}
	roots := b.aliasRoots(words, ranked)
	var totalBytes, totalMeanings uint64
	for i, word := range words {
		totalBytes += uint64(len(word))
		if roots[i] == i {
			totalMeanings += uint64(len(ranked[i]))
			for _, m := range ranked[i] {
				totalBytes += uint64(len(m))
			}
		}
	}
	if totalBytes > math.MaxUint32 || totalBytes > math.MaxInt {
		return nil, fmt.Errorf("词库文本总量过大（%d 字节），超出索引上限", totalBytes)
	}
	if totalMeanings > math.MaxUint32 || totalMeanings > math.MaxInt {
		return nil, fmt.Errorf("释义总数过大（%d 条），超出索引上限", totalMeanings)
	}

	// 词头连续存放在前，稍后只需按词长累加就能还原每个键。
	buf := make([]byte, 0, int(totalBytes))
	for _, word := range words {
		buf = append(buf, word...)
	}
	meaningSpans := make([]TextSpan, 0, int(totalMeanings))
	spans := make([]MeaningSpan, len(words))
	for i, list := range ranked {
		if roots[i] != i {
			continue
		}
		spans[i] = MeaningSpan{Offset: uint32(len(meaningSpans)), Length: uint32(len(list))}
		for _, m := range list {
			meaningSpans = append(meaningSpans, TextSpan{Offset: uint32(len(buf)), Length: uint32(len(m))})
			buf = append(buf, m...)
		}
	}

	// 冻结后不再写入 buf，词头和释义共享同一块只读字节池。
	arena := unsafe.String(unsafe.SliceData(buf), len(buf))
	entries := make(map[string]MeaningSpan, len(words))
	sortedKeys := make([]TextSpan, len(words))
	offset := 0
	for i, word := range words {
		end := offset + len(word)
		entries[arena[offset:end]] = spans[roots[i]]
		sortedKeys[i] = TextSpan{Offset: uint32(offset), Length: uint32(len(word))}
		offset = end
	}
	return NewBaseIndexWithSortedKeys(arena, meaningSpans, sortedKeys, entries), nil
}

// CleanQuery 清理用户查询词头中的首尾空白及常见不可见零宽字符（如从网页/PDF 复制带入的 ZWSP/BOM）。
func CleanQuery(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.ContainsAny(s, "\u200B\u200C\u200D\uFEFF") {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\u200B', '\u200C', '\u200D', '\uFEFF':
			continue
		default:
			sb.WriteRune(r)
		}
	}
	return strings.TrimSpace(sb.String())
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
