package loader

import (
	"bufio"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

type tableLayout struct {
	hasHeader bool
	wordCol   int
	simpCol   int
	tradCol   int
	transCols []int
}

func detectTableHeader(cols []string) (tableLayout, bool) {
	layout := tableLayout{
		wordCol: -1,
		simpCol: -1,
		tradCol: -1,
	}
	matched := 0
	for i, raw := range cols {
		name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "\uFEFF")))
		switch name {
		case "word", "term", "headword", "zh", "chinese":
			layout.wordCol = i
			matched++
		case "simplified", "simp":
			layout.simpCol = i
			matched++
		case "traditional", "trad":
			layout.tradCol = i
			matched++
		case "translation", "translations", "meaning", "meanings", "gloss", "glosses", "en", "english":
			layout.transCols = append(layout.transCols, i)
			matched++
		}
	}
	if matched >= 2 && len(layout.transCols) > 0 && (layout.wordCol >= 0 || layout.simpCol >= 0 || layout.tradCol >= 0) {
		layout.hasHeader = true
		return layout, true
	}
	return tableLayout{}, false
}

func splitPipedMeanings(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	return dict.CleanMeanings(strings.Split(raw, "|"))
}

// LoadTSVInto 加载自定义 TSV 词库，支持可选表头、UTF-8 BOM、'#' 注释与 '|' 分隔多释义。
func LoadTSVInto(r io.Reader, builder *dict.Builder, sourceName string) (parsed int, skipped int, err error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var layout tableLayout
	headerChecked := false
	lineNum := 0

	for {
		rawLine, rErr := reader.ReadBytes('\n')
		if len(rawLine) > 0 {
			lineNum++
			line := strings.TrimRight(string(rawLine), "\r\n")
			if lineNum == 1 {
				line = strings.TrimPrefix(line, "\uFEFF")
			}
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				cols := strings.Split(line, "\t")
				if !headerChecked {
					headerChecked = true
					if detected, ok := detectTableHeader(cols); ok {
						layout = detected
						goto nextLine
					}
				}
				if ok := ingestTableRow(cols, layout, builder); ok {
					parsed++
				} else {
					skipped++
					log.Printf("警告: TSV %s 第 %d 行字段不足或无有效释义已跳过", sourceName, lineNum)
				}
			}
		}
	nextLine:
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			return parsed, skipped, fmt.Errorf("读取 TSV %s 失败: %w", sourceName, rErr)
		}
	}
	return parsed, skipped, nil
}

// LoadCSVInto 加载自定义 CSV 词库，支持可选表头、双引号转义、'#' 注释与 '|' 分隔多释义。
func LoadCSVInto(r io.Reader, builder *dict.Builder, sourceName string) (parsed int, skipped int, err error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.Comment = '#'
	cr.LazyQuotes = true

	var layout tableLayout
	headerChecked := false
	rowNum := 0

	for {
		cols, rErr := cr.Read()
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			skipped++
			log.Printf("警告: CSV %s 读取异常行已跳过: %v", sourceName, rErr)
			continue
		}
		rowNum++
		if rowNum == 1 && len(cols) > 0 {
			cols[0] = strings.TrimPrefix(cols[0], "\uFEFF")
		}
		if len(cols) == 0 {
			continue
		}
		allEmpty := true
		for _, c := range cols {
			if strings.TrimSpace(c) != "" {
				allEmpty = false
				break
			}
		}
		if allEmpty {
			continue
		}

		if !headerChecked {
			headerChecked = true
			if detected, ok := detectTableHeader(cols); ok {
				layout = detected
				continue
			}
		}
		if ok := ingestTableRow(cols, layout, builder); ok {
			parsed++
		} else {
			skipped++
			log.Printf("警告: CSV %s 第 %d 行字段不足或无有效释义已跳过", sourceName, rowNum)
		}
	}
	return parsed, skipped, nil
}

func ingestTableRow(cols []string, layout tableLayout, builder *dict.Builder) bool {
	if !layout.hasHeader {
		if len(cols) < 2 {
			return false
		}
		word := strings.TrimSpace(cols[0])
		if word == "" {
			return false
		}
		meanings := make([]string, 0, len(cols)-1)
		for _, c := range cols[1:] {
			for _, m := range splitPipedMeanings(c) {
				if !slices.Contains(meanings, m) {
					meanings = append(meanings, m)
				}
			}
		}
		if len(meanings) == 0 {
			return false
		}
		builder.Add(word, meanings...)
		return true
	}

	getCol := func(idx int) string {
		if idx < 0 || idx >= len(cols) {
			return ""
		}
		return strings.TrimSpace(cols[idx])
	}

	meanings := make([]string, 0, len(layout.transCols))
	for _, ti := range layout.transCols {
		for _, m := range splitPipedMeanings(getCol(ti)) {
			if !slices.Contains(meanings, m) {
				meanings = append(meanings, m)
			}
		}
	}
	if len(meanings) == 0 {
		return false
	}

	word := getCol(layout.wordCol)
	simp := getCol(layout.simpCol)
	trad := getCol(layout.tradCol)

	added := false
	if simp != "" {
		builder.Add(simp, meanings...)
		added = true
	}
	if trad != "" && trad != simp {
		builder.Add(trad, meanings...)
		added = true
		if simp != "" {
			builder.RecordAliasHint(trad, simp)
		}
	}
	if word != "" && word != simp && word != trad {
		builder.Add(word, meanings...)
		added = true
	}
	return added
}
