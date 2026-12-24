package loader

import (
	"archive/zip"
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

// CEDICTEntry 表示从 CC-CEDICT 单行文本解析出的结构化词条。
// 通用格式：繁体词头 简体词头 [pin1 yin1] /释义1/释义2/
type CEDICTEntry struct {
	Traditional string
	Simplified  string
	Pinyin      string
	Meanings    []string
}

// ParseCEDICTLine 解析 CC-CEDICT 单行文本。
// 返回值约定：
//   - (entry, true, nil)  ：有效词条
//   - (zero, false, nil)  ：空行或 '#' 注释行，应跳过
//   - (zero, false, err)  ：格式异常的坏行
func ParseCEDICTLine(line string) (CEDICTEntry, bool, error) {
	line = strings.TrimPrefix(line, "\uFEFF")
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return CEDICTEntry{}, false, nil
	}

	openBracket := strings.IndexByte(line, '[')
	closeBracket := strings.IndexByte(line, ']')
	if openBracket <= 0 || closeBracket <= openBracket {
		return CEDICTEntry{}, false, errors.New("缺少合法的拼音方括号 [...]")
	}

	headwords := strings.Fields(line[:openBracket])
	if len(headwords) != 2 {
		return CEDICTEntry{}, false, fmt.Errorf("词头字段数异常，期望 2 个（繁体 简体），实际 %d 个", len(headwords))
	}

	pinyin := strings.TrimSpace(line[openBracket+1 : closeBracket])
	rest := strings.TrimSpace(line[closeBracket+1:])
	if len(rest) < 2 || !strings.HasPrefix(rest, "/") || !strings.HasSuffix(rest, "/") {
		return CEDICTEntry{}, false, errors.New("释义未以 '/' 包裹")
	}

	rawMeanings := strings.Split(rest[1:len(rest)-1], "/")
	meanings := make([]string, 0, len(rawMeanings))
	for _, raw := range rawMeanings {
		m := strings.TrimSpace(raw)
		if m != "" {
			meanings = append(meanings, m)
		}
	}
	if len(meanings) == 0 {
		return CEDICTEntry{}, false, errors.New("词条未包含有效英文释义")
	}

	return CEDICTEntry{
		Traditional: headwords[0],
		Simplified:  headwords[1],
		Pinyin:      pinyin,
		Meanings:    meanings,
	}, true, nil
}

// LoadCEDICTInto 将 CC-CEDICT 文本流解析并追加到指定的 Builder。
func LoadCEDICTInto(r io.Reader, builder *dict.Builder, sourceName string) (parsed int, skipped int, err error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		entry, ok, parseErr := ParseCEDICTLine(scanner.Text())
		if parseErr != nil {
			skipped++
			if sourceName != "" {
				log.Printf("警告: 词库 %s 第 %d 行格式异常已跳过: %v", sourceName, lineNum, parseErr)
			} else {
				log.Printf("警告: 词库第 %d 行格式异常已跳过: %v", lineNum, parseErr)
			}
			continue
		}
		if !ok {
			continue
		}

		builder.Add(entry.Simplified, entry.Meanings...)
		if entry.Traditional != entry.Simplified {
			builder.Add(entry.Traditional, entry.Meanings...)
			builder.RecordAliasHint(entry.Traditional, entry.Simplified)
		}
		parsed++
	}

	if scanErr := scanner.Err(); scanErr != nil {
		return parsed, skipped, fmt.Errorf("扫描词库内容失败: %w", scanErr)
	}
	return parsed, skipped, nil
}

// LoadCEDICT 从任意 io.Reader 流式解析 CC-CEDICT 并构建紧凑只读词典存储。
func LoadCEDICT(r io.Reader) (*dict.Store, dict.Stats, error) {
	builder := dict.NewBuilder(200000, 0)
	builder.SetSource(0, dict.SourceCEDICT)
	parsed, skipped, err := LoadCEDICTInto(r, builder, "")
	stats := dict.Stats{
		LinesParsed:   parsed,
		SkippedLines:  skipped,
		SourcesLoaded: 1,
	}
	if err != nil {
		return nil, stats, err
	}
	if stats.LinesParsed == 0 {
		return nil, stats, errors.New("词库中未解析到任何有效词条")
	}

	base, err := builder.Compact()
	if err != nil {
		return nil, stats, err
	}
	store := dict.NewStoreFromBase(base, "")
	stats.Headwords = store.Size()
	return store, stats, nil
}

// LoadCEDICTFile 加载本地 CC-CEDICT 文件，自动识别普通 .u8/.txt 文本与 .zip 压缩包。
func LoadCEDICTFile(path string) (*dict.Store, dict.Stats, error) {
	if strings.EqualFold(filepath.Ext(path), ".zip") {
		return loadCEDICTZip(path)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, dict.Stats{}, fmt.Errorf("打开词库文件 %q 失败: %w", path, err)
	}
	defer f.Close()

	return LoadCEDICT(f)
}

func loadCEDICTZip(path string) (*dict.Store, dict.Stats, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, dict.Stats{}, fmt.Errorf("打开词库压缩包 %q 失败: %w", path, err)
	}
	defer zr.Close()

	var target *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || strings.HasPrefix(f.Name, "__MACOSX/") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(f.Name))
		if ext == ".u8" {
			target = f
			break
		}
		if ext == ".txt" && target == nil {
			target = f
		}
	}
	if target == nil {
		return nil, dict.Stats{}, fmt.Errorf("压缩包 %q 中未找到 .u8 或 .txt 词库文件", path)
	}

	rc, err := target.Open()
	if err != nil {
		return nil, dict.Stats{}, fmt.Errorf("读取压缩包内文件 %q 失败: %w", target.Name, err)
	}
	defer rc.Close()

	return LoadCEDICT(rc)
}
