package dict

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

const (
	// overlayShardCount 为自定义增量层的分片数（2 的幂），用于消除整表拷贝写放大。
	overlayShardCount = 64
	overlayShardMask  = overlayShardCount - 1
)

// customRecord 表示持久化到 JSONL 增量文件的单条新增记录。
type customRecord struct {
	Word         string   `json:"word"`
	Translations []string `json:"translations"`
}

type overlayShardData struct {
	entries map[string][]string
}

type overlayShard struct {
	mu    sync.Mutex
	state atomic.Pointer[overlayShardData]
}

// shardIndex 使用内联 FNV-1a 64-bit 哈希定位自定义分片（零分配）。
func shardIndex(word string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(word); i++ {
		h ^= uint64(word[i])
		h *= prime64
	}
	return h & overlayShardMask
}

// Store 是生产环境使用的双层内存词典存储：
//   - base：启动时构建或从 .odict 直接装载的不可变紧凑索引（读路径 0 锁、0 分配）
//   - shards：64 分片 atomic.Pointer 不可变增量快照（读路径 0 锁；写入仅拷贝命中的 1/64 分片）
type Store struct {
	base         *BaseIndex
	shards       [overlayShardCount]overlayShard
	newHeadwords atomic.Int64 // 仅存在于增量层（不在基线中）的新词头数
	customWords  atomic.Int64 // 增量层覆盖/新增的词头总数
	writeMu      sync.Mutex
	customPath   string
}

// NewStoreFromBase 使用指定的只读基线索引与自定义增量文件路径创建词典存储。
func NewStoreFromBase(base *BaseIndex, customPath string) *Store {
	if base == nil {
		base = NewBaseIndex("", nil, nil)
	}
	return &Store{
		base:       base,
		customPath: strings.TrimSpace(customPath),
	}
}

// NewStore 创建一个空的双层词典存储（常用于内存测试与样例构造）。
func NewStore() *Store {
	return NewStoreFromBase(nil, "")
}

// Base 返回底层只读基线索引。
func (s *Store) Base() *BaseIndex {
	return s.base
}

// SetCustomPath 设置运行期自定义增量 JSONL 落盘路径。
func (s *Store) SetCustomPath(path string) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.customPath = strings.TrimSpace(path)
}

// Add 在内存中新增或追加释义（主要供单元测试使用，不写盘，保持调用顺序）。
func (s *Store) Add(word string, newMeanings ...string) {
	word = strings.TrimSpace(word)
	if word == "" {
		return
	}
	cleaned := CleanMeanings(newMeanings)

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.applyOverlaySingleLocked(word, cleaned, true, false)
}

// Has 无锁判断词头是否存在于基线或自定义增量层中（供切词 DP 高速查询使用）。
func (s *Store) Has(word string) bool {
	if s.customWords.Load() > 0 {
		if st := s.shards[shardIndex(word)].state.Load(); st != nil {
			if _, ok := st.entries[word]; ok {
				return true
			}
		}
	}
	return s.base.Has(word)
}

// BestMeaning 无锁、零分配返回某词头排名第一的最可能释义。
func (s *Store) BestMeaning(word string) (string, bool) {
	var best string
	found := s.VisitMeaningsLimit(word, 1, func(tr string) {
		best = tr
	})
	return best, found
}

// Find 只读查询词头全部释义（已按相关性降序排列）。
func (s *Store) Find(word string) ([]string, bool) {
	if s.customWords.Load() > 0 {
		if st := s.shards[shardIndex(word)].state.Load(); st != nil {
			if res, ok := st.entries[word]; ok {
				return res, true
			}
		}
	}
	return s.base.Find(word)
}

// VisitMeanings 以无锁、零分配方式遍历词头全部释义。
func (s *Store) VisitMeanings(word string, fn func(string)) bool {
	return s.VisitMeaningsLimit(word, 0, fn)
}

// VisitMeaningsLimit 以无锁、零分配方式按相关性顺序遍历词头前 limit 条释义（limit <= 0 表示全部）。
func (s *Store) VisitMeaningsLimit(word string, limit int, fn func(string)) bool {
	if s.customWords.Load() > 0 {
		if st := s.shards[shardIndex(word)].state.Load(); st != nil {
			if res, ok := st.entries[word]; ok {
				n := len(res)
				if limit > 0 && n > limit {
					n = limit
				}
				for i := 0; i < n; i++ {
					fn(res[i])
				}
				return true
			}
		}
	}
	return s.base.VisitLimit(word, limit, fn)
}

// Size 返回基线与增量层合并后的唯一词头总数。
func (s *Store) Size() int {
	return s.base.Size() + int(s.newHeadwords.Load())
}

// CustomCount 返回用户增量层已收录或更新的词头数量。
func (s *Store) CustomCount() int {
	return int(s.customWords.Load())
}

// AddCustomTranslation 持久化新增/置顶用户自定义释义并原子更新目标分片只读快照。
// 用户手动提交的新释义会优先置顶（成为最新 best 释义），避免被原有词库条目淹没。
func (s *Store) AddCustomTranslation(word string, newMeanings []string) ([]string, bool, int, error) {
	word = strings.TrimSpace(word)
	if word == "" {
		return nil, false, 0, errors.New("word is empty")
	}
	cleaned := CleanMeanings(newMeanings)
	if len(cleaned) == 0 {
		return nil, false, 0, errors.New("translations is empty")
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	existing, existed := s.findLocked(word)
	toAdd := make([]string, 0, len(cleaned))
	for _, m := range cleaned {
		if !slices.Contains(existing, m) {
			toAdd = append(toAdd, m)
		}
	}

	// 幂等处理：提交的释义已全部存在时直接返回当前列表，无需重复写盘。
	if existed && len(toAdd) == 0 {
		return existing, false, 0, nil
	}

	// Write-Ahead：先追加写入本地 JSONL 并刷盘，确保落盘成功后再更新内存快照。
	if s.customPath != "" {
		if err := appendCustomRecord(s.customPath, customRecord{
			Word:         word,
			Translations: toAdd,
		}); err != nil {
			return nil, false, 0, err
		}
	}

	// 用户运行期新增的释义置顶，优先作为 best 返回。
	merged := s.applyOverlaySingleLocked(word, toAdd, false, true)
	return merged, !existed, len(toAdd), nil
}

// LoadCustomFile 在服务启动时以 O(N) 复杂度批量重放已有的 JSONL 增量文件到分片快照。
func (s *Store) LoadCustomFile(path string) (int, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0, nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.customPath = path

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("打开自定义词库文件 %q 失败: %w", path, err)
	}
	defer f.Close()

	return s.loadCustomReaderLocked(f)
}

// LoadCustomReader 从任意 io.Reader 批量重放 JSONL 自定义增量记录。
func (s *Store) LoadCustomReader(r io.Reader) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.loadCustomReaderLocked(r)
}

func (s *Store) loadCustomReaderLocked(r io.Reader) (int, error) {
	var staged [overlayShardCount]map[string][]string
	var touched [overlayShardCount]bool

	reader := bufio.NewReaderSize(r, 64*1024)
	records := 0
	lineNum := 0

	for {
		rawLine, err := reader.ReadBytes('\n')
		if len(rawLine) > 0 {
			lineNum++
			line := strings.TrimSpace(strings.TrimPrefix(string(rawLine), "\uFEFF"))
			if line != "" {
				var rec customRecord
				if uErr := json.Unmarshal([]byte(line), &rec); uErr != nil {
					log.Printf("警告: 自定义词库第 %d 行 JSON 格式异常已跳过: %v", lineNum, uErr)
				} else {
					word := strings.TrimSpace(rec.Word)
					cleaned := CleanMeanings(rec.Translations)
					if word != "" && len(cleaned) > 0 {
						idx := shardIndex(word)
						m := staged[idx]
						if m == nil {
							oldSt := s.shards[idx].state.Load()
							initCap := 16
							if oldSt != nil {
								initCap = len(oldSt.entries) + 16
							}
							m = make(map[string][]string, initCap)
							if oldSt != nil {
								for k, v := range oldSt.entries {
									m[k] = v
								}
							}
							staged[idx] = m
							touched[idx] = true
						}

						existing, ok := m[word]
						if !ok {
							if baseList, inBase := s.base.Find(word); inBase {
								existing = baseList
							}
						}
						m[word] = prependUnique(cleaned, existing)
						records++
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return records, fmt.Errorf("读取自定义词库失败: %w", err)
		}
	}

	var deltaCustom int64
	var deltaNew int64
	for i := 0; i < overlayShardCount; i++ {
		if !touched[i] {
			continue
		}
		sh := &s.shards[i]
		sh.mu.Lock()
		oldSt := sh.state.Load()
		m := staged[i]
		for k, v := range m {
			if len(v) == 0 {
				m[k] = emptyStrings
			} else {
				m[k] = v[:len(v):len(v)]
			}
			var wasInShard bool
			if oldSt != nil {
				_, wasInShard = oldSt.entries[k]
			}
			if !wasInShard {
				deltaCustom++
				if !s.base.Has(k) {
					deltaNew++
				}
			}
		}
		sh.state.Store(&overlayShardData{entries: m})
		sh.mu.Unlock()
	}

	if deltaCustom != 0 {
		s.customWords.Add(deltaCustom)
	}
	if deltaNew != 0 {
		s.newHeadwords.Add(deltaNew)
	}
	return records, nil
}

func prependUnique(front, back []string) []string {
	merged := make([]string, 0, len(front)+len(back))
	for _, m := range front {
		if !slices.Contains(merged, m) {
			merged = append(merged, m)
		}
	}
	for _, m := range back {
		if !slices.Contains(merged, m) {
			merged = append(merged, m)
		}
	}
	return merged
}

func (s *Store) findLocked(word string) ([]string, bool) {
	if st := s.shards[shardIndex(word)].state.Load(); st != nil {
		if res, ok := st.entries[word]; ok {
			return res, true
		}
	}
	return s.base.Find(word)
}

func (s *Store) applyOverlaySingleLocked(word string, newMeanings []string, allowEmptyNewWord bool, prepend bool) []string {
	idx := shardIndex(word)
	sh := &s.shards[idx]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	oldSt := sh.state.Load()
	var existing []string
	var inShard bool
	var existed bool
	if oldSt != nil {
		existing, inShard = oldSt.entries[word]
		existed = inShard
	}
	if !inShard {
		existing, existed = s.base.Find(word)
	}

	var merged []string
	if prepend {
		merged = prependUnique(newMeanings, existing)
	} else {
		merged = prependUnique(existing, newMeanings)
	}
	if !existed && len(merged) == 0 && !allowEmptyNewWord {
		return emptyStrings
	}
	if len(merged) == 0 {
		merged = emptyStrings
	} else {
		merged = merged[:len(merged):len(merged)]
	}

	oldSize := 0
	if oldSt != nil {
		oldSize = len(oldSt.entries)
	}
	nextEntries := make(map[string][]string, oldSize+1)
	if oldSt != nil {
		for k, v := range oldSt.entries {
			nextEntries[k] = v
		}
	}
	nextEntries[word] = merged

	sh.state.Store(&overlayShardData{entries: nextEntries})

	if !inShard {
		s.customWords.Add(1)
		if !s.base.Has(word) {
			s.newHeadwords.Add(1)
		}
	}
	return merged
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

// CompactCustomFile 对本地 JSONL 增量文件执行去重合并并原子替换（保持最新提交释义在前的优先级）。
func CompactCustomFile(path string) (beforeRecords int, afterRecords int, err error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0, 0, errors.New("custom dict path is empty")
	}

	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("打开自定义词库文件 %q 失败: %w", path, err)
	}

	order := make([]string, 0, 256)
	merged := make(map[string][]string, 256)
	reader := bufio.NewReaderSize(f, 64*1024)
	lineNum := 0

	for {
		rawLine, rErr := reader.ReadBytes('\n')
		if len(rawLine) > 0 {
			lineNum++
			line := strings.TrimSpace(strings.TrimPrefix(string(rawLine), "\uFEFF"))
			if line != "" {
				var rec customRecord
				if uErr := json.Unmarshal([]byte(line), &rec); uErr != nil {
					log.Printf("警告: 压缩时跳过第 %d 行非法 JSON: %v", lineNum, uErr)
				} else {
					word := strings.TrimSpace(rec.Word)
					cleaned := CleanMeanings(rec.Translations)
					if word != "" && len(cleaned) > 0 {
						beforeRecords++
						list, ok := merged[word]
						if !ok {
							order = append(order, word)
						}
						merged[word] = prependUnique(cleaned, list)
					}
				}
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			_ = f.Close()
			return beforeRecords, 0, fmt.Errorf("读取自定义词库失败: %w", rErr)
		}
	}
	if err := f.Close(); err != nil {
		return beforeRecords, 0, err
	}

	tmpPath := path + ".compact.tmp"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return beforeRecords, 0, fmt.Errorf("创建临时文件 %q 失败: %w", tmpPath, err)
	}
	bw := bufio.NewWriterSize(out, 64*1024)
	for _, word := range order {
		payload, mErr := json.Marshal(customRecord{
			Word:         word,
			Translations: merged[word],
		})
		if mErr != nil {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return beforeRecords, 0, mErr
		}
		payload = append(payload, '\n')
		if _, wErr := bw.Write(payload); wErr != nil {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return beforeRecords, 0, wErr
		}
		afterRecords++
	}
	if err := bw.Flush(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return beforeRecords, 0, err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return beforeRecords, 0, err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return beforeRecords, 0, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return beforeRecords, 0, fmt.Errorf("替换自定义词库文件 %q 失败: %w", path, err)
	}
	return beforeRecords, afterRecords, nil
}
