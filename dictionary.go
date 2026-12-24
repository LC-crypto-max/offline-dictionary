package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// meaningSpan 表示紧凑只读索引中某词头在扁平释义池中的区间，占 8 字节且不含指针，避免 GC 扫描。
type meaningSpan struct {
	offset uint32
	length uint32
}

// baseIndex 是启动时构建完成的不可变紧凑词典索引。
// 所有字符串字节集中在单块 arena 中，所有释义切片集中在单块 meanings 池中，显著降低堆对象数与 GC 压力。
type baseIndex struct {
	arena    string
	meanings []string
	entries  map[string]meaningSpan
}

// dictBuilder 仅在启动加载阶段使用，收集完毕后通过 compact() 转为紧凑只读的 baseIndex 并释放临时对象。
type dictBuilder struct {
	entries    map[string][]string
	tradToSimp map[string]string
}

func newDictBuilder(estimatedHeadwords int) *dictBuilder {
	if estimatedHeadwords < 0 {
		estimatedHeadwords = 0
	}
	return &dictBuilder{
		entries:    make(map[string][]string, estimatedHeadwords),
		tradToSimp: make(map[string]string, estimatedHeadwords/2),
	}
}

func (b *dictBuilder) add(word string, newMeanings ...string) {
	word = strings.TrimSpace(word)
	if word == "" {
		return
	}

	list, ok := b.entries[word]
	if !ok {
		list = make([]string, 0, len(newMeanings))
	}
	for _, m := range newMeanings {
		m = strings.TrimSpace(m)
		if m == "" || slices.Contains(list, m) {
			continue
		}
		list = append(list, m)
	}
	b.entries[word] = list
}

func (b *dictBuilder) recordAliasHint(trad, simp string) {
	if trad != "" && simp != "" && trad != simp {
		b.tradToSimp[trad] = simp
	}
}

// compact 将临时构建表打包成单块字节 arena + 扁平释义池 + 无指针 meaningSpan 索引。
// 简繁释义完全一致时共享同一 meaningSpan，进一步节省内存。
func (b *dictBuilder) compact() *baseIndex {
	// 1. 识别可以与简体共享 meaningSpan 的繁体词头，减少重复释义存储。
	sharedTrad := make(map[string]string, len(b.tradToSimp))
	for trad, simp := range b.tradToSimp {
		tradList, okT := b.entries[trad]
		simpList, okS := b.entries[simp]
		if okT && okS && slices.Equal(tradList, simpList) {
			sharedTrad[trad] = simp
		}
	}

	// 2. 预计算 arena 总字节数与 meanings 池总长度，实现一次性精确分配。
	totalBytes := 0
	totalMeanings := 0
	for word, list := range b.entries {
		totalBytes += len(word)
		if _, isShared := sharedTrad[word]; !isShared {
			totalMeanings += len(list)
			for _, m := range list {
				totalBytes += len(m)
			}
		}
	}

	// 3. 写入单块连续字节缓冲，先记录各字符串在缓冲中的起止偏移。
	buf := make([]byte, 0, totalBytes)
	appendText := func(s string) (int, int) {
		start := len(buf)
		buf = append(buf, s...)
		return start, len(buf)
	}

	type rawKeySpan struct {
		keyStart int
		keyEnd   int
		span     meaningSpan
	}
	type rawMeaningPos struct {
		start int
		end   int
	}

	meaningPositions := make([]rawMeaningPos, 0, totalMeanings)
	primarySpans := make(map[string]meaningSpan, len(b.entries)-len(sharedTrad))
	keyRecords := make([]rawKeySpan, 0, len(b.entries))

	// 先处理非共享词头（含所有简体词头与独立释义的繁体词头）。
	for word, list := range b.entries {
		if _, isShared := sharedTrad[word]; isShared {
			continue
		}
		ks, ke := appendText(word)
		offset := uint32(len(meaningPositions))
		for _, m := range list {
			ms, me := appendText(m)
			meaningPositions = append(meaningPositions, rawMeaningPos{start: ms, end: me})
		}
		sp := meaningSpan{offset: offset, length: uint32(len(list))}
		primarySpans[word] = sp
		keyRecords = append(keyRecords, rawKeySpan{keyStart: ks, keyEnd: ke, span: sp})
	}

	// 再为释义完全相同的繁体词头绑定共享 span。
	for trad, simp := range sharedTrad {
		ks, ke := appendText(trad)
		keyRecords = append(keyRecords, rawKeySpan{
			keyStart: ks,
			keyEnd:   ke,
			span:     primarySpans[simp],
		})
	}

	// 4. 一次性转为不可变 string arena，并组装扁平 meanings 池与最终紧凑 map。
	arena := string(buf)
	meanings := make([]string, len(meaningPositions))
	for i, pos := range meaningPositions {
		meanings[i] = arena[pos.start:pos.end]
	}

	entries := make(map[string]meaningSpan, len(keyRecords))
	for _, rec := range keyRecords {
		entries[arena[rec.keyStart:rec.keyEnd]] = rec.span
	}

	return &baseIndex{
		arena:    arena,
		meanings: meanings,
		entries:  entries,
	}
}

var emptyStrings = []string{}

func (bi *baseIndex) find(word string) ([]string, bool) {
	if bi == nil {
		return nil, false
	}
	span, ok := bi.entries[word]
	if !ok {
		return nil, false
	}
	if span.length == 0 {
		return emptyStrings, true
	}
	end := span.offset + span.length
	return bi.meanings[span.offset:end:end], true
}

func (bi *baseIndex) size() int {
	if bi == nil {
		return 0
	}
	return len(bi.entries)
}

// customRecord 表示持久化到 JSONL 增量文件的单条新增记录。
type customRecord struct {
	Word         string   `json:"word"`
	Translations []string `json:"translations"`
}

// customOverlay 是用户自定义释义的不可变内存快照。
// 每条已触及的词头直接保存与基线合并后的完整只读切片，确保读路径 0 锁、0 合并、0 分配。
type customOverlay struct {
	entries        map[string][]string
	newHeadwords   int // 仅存在于增量层（不在基线中）的新词头数
	customWordsCnt int // 增量层覆盖/新增的词头总数
}

// dict 是生产环境使用的双层词典：
//   - base：启动时构建的不可变紧凑索引（读路径 0 锁）
//   - overlay：通过 atomic.Pointer 发布的不可变增量快照（读路径 0 锁，写路径串行落盘后原子切换）
type dict struct {
	base       *baseIndex
	overlay    atomic.Pointer[customOverlay]
	writeMu    sync.Mutex
	customPath string
}

func newDictFromBase(base *baseIndex, customPath string) *dict {
	return &dict{
		base:       base,
		customPath: strings.TrimSpace(customPath),
	}
}

// newDict 用于内存测试或样例构造，底层同样使用双层结构。
func newDict() *dict {
	return &dict{
		base: &baseIndex{entries: make(map[string]meaningSpan)},
	}
}

// add 在内存中新增或追加释义（主要供单元测试使用，不写盘）。
func (d *dict) add(word string, newMeanings ...string) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	word = strings.TrimSpace(word)
	if word == "" {
		return
	}
	cleaned := cleanMeanings(newMeanings)
	d.applyOverlayLocked(word, cleaned, true)
}

// find 只读查询词头释义，读路径完全无锁且零分配。
// 返回的切片为只读视图，调用方不得就地修改。
func (d *dict) find(word string) ([]string, bool) {
	if ov := d.overlay.Load(); ov != nil {
		if res, ok := ov.entries[word]; ok {
			return res, true
		}
	}
	return d.base.find(word)
}

// size 返回基线与增量层合并后的唯一词头总数。
func (d *dict) size() int {
	total := d.base.size()
	if ov := d.overlay.Load(); ov != nil {
		total += ov.newHeadwords
	}
	return total
}

// customCount 返回用户增量层已收录/更新的词头数量。
func (d *dict) customCount() int {
	if ov := d.overlay.Load(); ov != nil {
		return ov.customWordsCnt
	}
	return 0
}

// addCustomTranslation 持久化新增/追加用户释义并原子更新只读快照。
// 返回：更新后的完整释义列表、是否为全新词头、本次实际新增释义条数、错误。
func (d *dict) addCustomTranslation(word string, newMeanings []string) ([]string, bool, int, error) {
	word = strings.TrimSpace(word)
	if word == "" {
		return nil, false, 0, errors.New("word is empty")
	}
	cleaned := cleanMeanings(newMeanings)
	if len(cleaned) == 0 {
		return nil, false, 0, errors.New("translations is empty")
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()

	existing, existed := d.findLocked(word)
	toAdd := make([]string, 0, len(cleaned))
	for _, m := range cleaned {
		if !slices.Contains(existing, m) {
			toAdd = append(toAdd, m)
		}
	}

	// 幂等处理：如果提交的释义已全部存在，直接返回当前结果，无需重复写盘。
	if existed && len(toAdd) == 0 {
		return existing, false, 0, nil
	}

	// Write-Ahead：先追加写入本地 JSONL 并刷盘，确保落盘成功后再更新内存快照。
	if d.customPath != "" {
		if err := appendCustomRecord(d.customPath, customRecord{
			Word:         word,
			Translations: toAdd,
		}); err != nil {
			return nil, false, 0, err
		}
	}

	merged := d.applyOverlayLocked(word, toAdd, false)
	return merged, !existed, len(toAdd), nil
}

// loadCustomFile 在服务启动时重放已有的 JSONL 增量文件到内存快照。
// 若文件不存在则返回 (0, nil)，在首次写入时再按需创建。
func (d *dict) loadCustomFile(path string) (int, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0, nil
	}

	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	d.customPath = path

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("打开自定义词库文件 %q 失败: %w", path, err)
	}
	defer f.Close()

	return d.loadCustomReaderLocked(f)
}

func (d *dict) loadCustomReaderLocked(r io.Reader) (int, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)

	records := 0
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec customRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			log.Printf("警告: 自定义词库第 %d 行 JSON 格式异常已跳过: %v", lineNum, err)
			continue
		}
		word := strings.TrimSpace(rec.Word)
		cleaned := cleanMeanings(rec.Translations)
		if word == "" || len(cleaned) == 0 {
			continue
		}
		d.applyOverlayLocked(word, cleaned, false)
		records++
	}
	if err := scanner.Err(); err != nil {
		return records, fmt.Errorf("读取自定义词库失败: %w", err)
	}
	return records, nil
}

func (d *dict) findLocked(word string) ([]string, bool) {
	if ov := d.overlay.Load(); ov != nil {
		if res, ok := ov.entries[word]; ok {
			return res, true
		}
	}
	return d.base.find(word)
}

func (d *dict) applyOverlayLocked(word string, newMeanings []string, allowEmptyNewWord bool) []string {
	existing, existed := d.findLocked(word)
	merged := make([]string, len(existing), len(existing)+len(newMeanings))
	copy(merged, existing)
	for _, m := range newMeanings {
		if !slices.Contains(merged, m) {
			merged = append(merged, m)
		}
	}
	if !existed && len(merged) == 0 && !allowEmptyNewWord {
		return emptyStrings
	}
	if len(merged) == 0 {
		merged = emptyStrings
	} else {
		merged = merged[:len(merged):len(merged)]
	}

	oldOv := d.overlay.Load()
	oldSize := 0
	if oldOv != nil {
		oldSize = len(oldOv.entries)
	}
	nextEntries := make(map[string][]string, oldSize+1)
	if oldOv != nil {
		for k, v := range oldOv.entries {
			nextEntries[k] = v
		}
	}
	nextEntries[word] = merged

	newHeadwords := 0
	for k := range nextEntries {
		if _, inBase := d.base.find(k); !inBase {
			newHeadwords++
		}
	}

	d.overlay.Store(&customOverlay{
		entries:        nextEntries,
		newHeadwords:   newHeadwords,
		customWordsCnt: len(nextEntries),
	})
	return merged
}

func cleanMeanings(raw []string) []string {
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

func appendCustomRecord(path string, rec customRecord) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建自定义词库目录 %q 失败: %w", dir, err)
		}
	}

	payload, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("序列化自定义词条失败: %w", err)
	}
	payload = append(payload, '\n')

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("打开自定义词库文件 %q 写入失败: %w", path, err)
	}

	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		return fmt.Errorf("写入自定义词库文件 %q 失败: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("刷盘自定义词库文件 %q 失败: %w", path, err)
	}
	return f.Close()
}
