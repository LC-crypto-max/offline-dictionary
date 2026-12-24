package main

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
)

// cedictEntry 表示从 CC-CEDICT 单行文本解析出的结构化词条。
// 通用格式：繁体词头 简体词头 [pin1 yin1] /释义1/释义2/
type cedictEntry struct {
	Traditional string
	Simplified  string
	Pinyin      string
	Meanings    []string
}

// loadStats 记录一次词库加载的统计信息。
type loadStats struct {
	LinesParsed   int // 成功解析的基线词条行数
	Headwords     int // 索引词头总数（含简繁）
	SkippedLines  int // 跳过的格式异常行数
	CustomRecords int // 启动时重放的自定义增量记录数
}

// parseCEDICTLine 解析 CC-CEDICT 单行文本。
// 返回值约定：
//   - (entry, true, nil)  ：有效词条
//   - (zero, false, nil)  ：空行或 '#' 注释行，应跳过
//   - (zero, false, err)  ：格式异常的坏行
func parseCEDICTLine(line string) (cedictEntry, bool, error) {
	line = strings.TrimPrefix(line, "\uFEFF")
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return cedictEntry{}, false, nil
	}

	openBracket := strings.IndexByte(line, '[')
	closeBracket := strings.IndexByte(line, ']')
	if openBracket <= 0 || closeBracket <= openBracket {
		return cedictEntry{}, false, errors.New("缺少合法的拼音方括号 [...]")
	}

	headwords := strings.Fields(line[:openBracket])
	if len(headwords) != 2 {
		return cedictEntry{}, false, fmt.Errorf("词头字段数异常，期望 2 个（繁体 简体），实际 %d 个", len(headwords))
	}

	pinyin := strings.TrimSpace(line[openBracket+1 : closeBracket])
	rest := strings.TrimSpace(line[closeBracket+1:])
	if len(rest) < 2 || !strings.HasPrefix(rest, "/") || !strings.HasSuffix(rest, "/") {
		return cedictEntry{}, false, errors.New("释义未以 '/' 包裹")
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
		return cedictEntry{}, false, errors.New("词条未包含有效英文释义")
	}

	return cedictEntry{
		Traditional: headwords[0],
		Simplified:  headwords[1],
		Pinyin:      pinyin,
		Meanings:    meanings,
	}, true, nil
}

// loadCEDICT 从任意 io.Reader 流式解析 CC-CEDICT 并构建紧凑只读内存词典。
// 预分配构建表，解析完成后调用 compact() 压缩为单块 arena 与无指针偏移表。
func loadCEDICT(r io.Reader) (*dict, loadStats, error) {
	builder := newDictBuilder(200000)
	var stats loadStats

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNum := 0
	for scanner.Scan() {
		lineNum++
		entry, ok, err := parseCEDICTLine(scanner.Text())
		if err != nil {
			stats.SkippedLines++
			log.Printf("警告: 词库第 %d 行格式异常已跳过: %v", lineNum, err)
			continue
		}
		if !ok {
			continue
		}

		builder.add(entry.Simplified, entry.Meanings...)
		if entry.Traditional != entry.Simplified {
			builder.add(entry.Traditional, entry.Meanings...)
			builder.recordAliasHint(entry.Traditional, entry.Simplified)
		}
		stats.LinesParsed++
	}

	if err := scanner.Err(); err != nil {
		return nil, stats, fmt.Errorf("扫描词库内容失败: %w", err)
	}
	if stats.LinesParsed == 0 {
		return nil, stats, errors.New("词库中未解析到任何有效词条")
	}

	base := builder.compact()
	d := newDictFromBase(base, "")
	stats.Headwords = d.size()
	return d, stats, nil
}

// loadCEDICTFile 加载本地词库文件，自动识别普通 .u8/.txt 文本与 .zip 压缩包。
func loadCEDICTFile(path string) (*dict, loadStats, error) {
	if strings.EqualFold(filepath.Ext(path), ".zip") {
		return loadCEDICTZip(path)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, loadStats{}, fmt.Errorf("打开词库文件 %q 失败: %w", path, err)
	}
	defer f.Close()

	return loadCEDICT(f)
}

func loadCEDICTZip(path string) (*dict, loadStats, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, loadStats{}, fmt.Errorf("打开词库压缩包 %q 失败: %w", path, err)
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
		return nil, loadStats{}, fmt.Errorf("压缩包 %q 中未找到 .u8 或 .txt 词库文件", path)
	}

	rc, err := target.Open()
	if err != nil {
		return nil, loadStats{}, fmt.Errorf("读取压缩包内文件 %q 失败: %w", target.Name, err)
	}
	defer rc.Close()

	return loadCEDICT(rc)
}
