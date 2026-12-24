package loader

import (
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/LC-crypto-max/offline-dictionary/internal/codec"
	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

// Options 控制多词库合并加载的行为。
type Options struct {
	MaxMeanings int // 合并多词库时单条词头保留的最大释义数（<=0 表示不限制）
}

type sourceKind int

const (
	sourceUnknown sourceKind = iota
	sourceODict
	sourceCEDICT
	sourceJSONL
	sourceTSV
	sourceCSV
	sourceZip
)

const defaultDictDir = "data/dicts.d"

var defaultDictCandidates = []string{
	"data/dictionary.odict",
	"data/dictionary.odict.gz",
	"data/cedict_ts.u8",
	"data/cedict_1_0_ts_utf-8_mdbg.zip",
}

func detectSourceKind(name string) (kind sourceKind, isGzip bool) {
	lower := strings.ToLower(strings.TrimSpace(filepath.Base(name)))
	if strings.HasSuffix(lower, ".gz") {
		isGzip = true
		lower = strings.TrimSuffix(lower, ".gz")
	}
	switch {
	case strings.HasSuffix(lower, ".odict"):
		return sourceODict, isGzip
	case strings.HasSuffix(lower, ".u8"), strings.HasSuffix(lower, ".cedict"), strings.HasSuffix(lower, ".txt"):
		return sourceCEDICT, isGzip
	case strings.HasSuffix(lower, ".jsonl"), strings.HasSuffix(lower, ".ndjson"):
		return sourceJSONL, isGzip
	case strings.HasSuffix(lower, ".tsv"):
		return sourceTSV, isGzip
	case strings.HasSuffix(lower, ".csv"):
		return sourceCSV, isGzip
	case strings.HasSuffix(lower, ".zip") && !isGzip:
		return sourceZip, false
	default:
		return sourceUnknown, isGzip
	}
}

func isSupportedDictFile(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	if strings.HasPrefix(base, ".") || base == "readme.txt" || base == "license.txt" || base == "custom_entries.jsonl" {
		return false
	}
	kind, _ := detectSourceKind(base)
	return kind != sourceUnknown
}

// ScanDir 按字典序扫描目录内全部受支持的静态词库文件（便于使用 10-/50-/80- 前缀控制优先级）。
func ScanDir(dir string) ([]string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读取词库目录 %q 失败: %w", dir, err)
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if isSupportedDictFile(entry.Name()) {
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}
	slices.Sort(files)
	return files, nil
}

// SplitPathList 解析逗号分隔的路径列表（保留 Windows 盘符冒号）。
func SplitPathList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ResolveSources 按优先级解析最终静态词库列表。
// 当显式路径与目录均为空时，自动探测 data/dicts.d/ -> data/dictionary.odict(.gz) -> data/cedict_*。
func ResolveSources(explicitPaths []string, dictDir string) ([]string, error) {
	resolved := make([]string, 0, len(explicitPaths)+4)
	seen := make(map[string]struct{})
	addUnique := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		cleaned := filepath.Clean(p)
		if _, dup := seen[cleaned]; dup {
			return
		}
		seen[cleaned] = struct{}{}
		resolved = append(resolved, p)
	}

	for _, p := range explicitPaths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("指定的词库路径 %q 不可用: %w", p, err)
		}
		if info.IsDir() {
			dirFiles, err := ScanDir(p)
			if err != nil {
				return nil, err
			}
			for _, f := range dirFiles {
				addUnique(f)
			}
			continue
		}
		addUnique(p)
	}

	if strings.TrimSpace(dictDir) != "" {
		dirFiles, err := ScanDir(dictDir)
		if err != nil {
			return nil, err
		}
		if len(dirFiles) == 0 && len(resolved) == 0 {
			return nil, fmt.Errorf("词库目录 %q 中未找到任何受支持的词库文件", dictDir)
		}
		for _, f := range dirFiles {
			addUnique(f)
		}
	}

	if len(resolved) > 0 {
		return resolved, nil
	}

	if info, err := os.Stat(defaultDictDir); err == nil && info.IsDir() {
		dirFiles, err := ScanDir(defaultDictDir)
		if err == nil && len(dirFiles) > 0 {
			return dirFiles, nil
		}
	}

	for _, candidate := range defaultDictCandidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return []string{candidate}, nil
		}
	}

	return nil, fmt.Errorf("未指定词库路径，且默认目录 (%s) 或默认文件 (%s) 下未找到词库，请通过 -dict / -dict-dir 或 DICT_PATH / DICT_DIR 指定",
		defaultDictDir, strings.Join(defaultDictCandidates, " / "))
}

// LoadSources 加载一个或多个本地静态词库，并构建生产只读词典存储。
// 快速路径：当仅加载单个 .odict/.odict.gz 文件时，直接反序列化为 BaseIndex，跳过 Builder 零额外峰值内存。
func LoadSources(paths []string, opts Options) (*dict.Store, dict.Stats, error) {
	if len(paths) == 0 {
		return nil, dict.Stats{}, errors.New("未提供任何词库源文件")
	}

	if len(paths) == 1 && codec.IsODictPath(paths[0]) {
		base, stats, err := codec.LoadFile(paths[0])
		if err != nil {
			return nil, dict.Stats{}, err
		}
		store := dict.NewStoreFromBase(base, "")
		stats.Headwords = store.Size()
		return store, stats, nil
	}

	builder := dict.NewBuilder(200000, opts.MaxMeanings)
	var totalStats dict.Stats

	for idx, p := range paths {
		parsed, skipped, err := loadSingleSourceInto(p, builder, idx)
		if err != nil {
			return nil, totalStats, fmt.Errorf("加载词库 %q 失败: %w", p, err)
		}
		totalStats.LinesParsed += parsed
		totalStats.SkippedLines += skipped
		totalStats.SourcesLoaded++
	}

	if totalStats.LinesParsed == 0 {
		return nil, totalStats, errors.New("所有指定词库中均未解析到有效词条")
	}

	base, err := builder.Compact()
	if err != nil {
		return nil, totalStats, err
	}
	store := dict.NewStoreFromBase(base, "")
	totalStats.Headwords = store.Size()
	return store, totalStats, nil
}

func loadSingleSourceInto(path string, builder *dict.Builder, sourceIdx int) (parsed int, skipped int, err error) {
	kind, isGzip := detectSourceKind(path)
	if kind == sourceUnknown {
		return 0, 0, fmt.Errorf("不支持的词库文件格式: %s（支持 .odict/.odict.gz/.u8/.zip/.jsonl/.jsonl.gz/.tsv/.tsv.gz/.csv/.csv.gz）", filepath.Base(path))
	}

	if kind == sourceODict {
		builder.SetSource(sourceIdx, dict.SourceODict)
		bi, stats, err := codec.LoadFile(path)
		if err != nil {
			return 0, 0, err
		}
		added := builder.AddFromBase(bi)
		if stats.LinesParsed > 0 {
			return stats.LinesParsed, 0, nil
		}
		return added, 0, nil
	}

	if kind == sourceZip {
		return loadZipSourceInto(path, builder, sourceIdx)
	}

	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()

	var r io.Reader = f
	if isGzip {
		gr, gErr := gzip.NewReader(f)
		if gErr != nil {
			return 0, 0, fmt.Errorf("解压 gzip 文件失败: %w", gErr)
		}
		defer gr.Close()
		r = gr
	}

	return loadReaderByKindInto(r, kind, builder, filepath.Base(path), sourceIdx)
}

func loadZipSourceInto(path string, builder *dict.Builder, sourceIdx int) (int, int, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return 0, 0, fmt.Errorf("打开压缩包失败: %w", err)
	}
	defer zr.Close()

	var candidates []*zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || strings.HasPrefix(f.Name, "__MACOSX/") {
			continue
		}
		if isSupportedDictFile(f.Name) {
			candidates = append(candidates, f)
		}
	}
	if len(candidates) == 0 {
		return 0, 0, fmt.Errorf("压缩包 %q 中未找到受支持的词库文件", path)
	}

	slices.SortFunc(candidates, func(a, b *zip.File) int {
		return strings.Compare(a.Name, b.Name)
	})

	totalParsed := 0
	totalSkipped := 0
	for _, zf := range candidates {
		kind, isGzip := detectSourceKind(zf.Name)
		if kind == sourceUnknown || kind == sourceZip {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return totalParsed, totalSkipped, fmt.Errorf("读取压缩包内文件 %q 失败: %w", zf.Name, err)
		}
		var r io.Reader = rc
		var gr *gzip.Reader
		if isGzip {
			gr, err = gzip.NewReader(rc)
			if err != nil {
				_ = rc.Close()
				return totalParsed, totalSkipped, fmt.Errorf("解压压缩包内 %q 失败: %w", zf.Name, err)
			}
			r = gr
		}

		var p, s int
		if kind == sourceODict {
			builder.SetSource(sourceIdx, dict.SourceODict)
			bi, stats, rErr := codec.Read(r)
			if rErr != nil {
				if gr != nil {
					_ = gr.Close()
				}
				_ = rc.Close()
				return totalParsed, totalSkipped, rErr
			}
			added := builder.AddFromBase(bi)
			if stats.LinesParsed > 0 {
				p = stats.LinesParsed
			} else {
				p = added
			}
		} else {
			p, s, err = loadReaderByKindInto(r, kind, builder, zf.Name, sourceIdx)
		}
		if gr != nil {
			_ = gr.Close()
		}
		_ = rc.Close()
		if err != nil {
			return totalParsed, totalSkipped, err
		}
		totalParsed += p
		totalSkipped += s
	}
	return totalParsed, totalSkipped, nil
}

func loadReaderByKindInto(r io.Reader, kind sourceKind, builder *dict.Builder, sourceName string, sourceIdx int) (int, int, error) {
	switch kind {
	case sourceCEDICT:
		builder.SetSource(sourceIdx, dict.SourceCEDICT)
		return LoadCEDICTInto(r, builder, sourceName)
	case sourceJSONL:
		return LoadJSONLInto(r, builder, sourceName, sourceIdx)
	case sourceTSV:
		builder.SetSource(sourceIdx, dict.SourceCustom)
		return LoadTSVInto(r, builder, sourceName)
	case sourceCSV:
		builder.SetSource(sourceIdx, dict.SourceCustom)
		return LoadCSVInto(r, builder, sourceName)
	default:
		return 0, 0, fmt.Errorf("未实现的词库格式: %v", kind)
	}
}
