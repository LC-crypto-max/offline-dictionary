package loader

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"unicode"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

// jsonlRecord 同时兼容通用自定义 JSONL 与 Kaikki.org (Wiktextract) 中文 Wiktionary JSONL。
type jsonlRecord struct {
	Word         string   `json:"word"`
	Simplified   string   `json:"simplified"`
	Traditional  string   `json:"traditional"`
	Translation  string   `json:"translation"`
	Translations []string `json:"translations"`

	LangCode string `json:"lang_code"`
	Pos      string `json:"pos"`
	Forms    []struct {
		Form string   `json:"form"`
		Tags []string `json:"tags"`
	} `json:"forms"`
	Senses []struct {
		Glosses    []string          `json:"glosses"`
		RawGlosses []string          `json:"raw_glosses"`
		Tags       []string          `json:"tags"`
		FormOf     []json.RawMessage `json:"form_of"`
		AltOf      []json.RawMessage `json:"alt_of"`
	} `json:"senses"`
}

// LoadJSONLInto 流式读取 JSONL（无单行长度上限，安全兼容 Kaikki.org 大单字词条）。
func LoadJSONLInto(r io.Reader, builder *dict.Builder, sourceName string, sourceIdx int) (parsed int, skipped int, err error) {
	reader := bufio.NewReaderSize(r, 128*1024)
	lineNum := 0

	for {
		rawLine, rErr := reader.ReadBytes('\n')
		if len(rawLine) > 0 {
			lineNum++
			line := strings.TrimSpace(strings.TrimPrefix(string(rawLine), "\uFEFF"))
			if line != "" && !strings.HasPrefix(line, "#") {
				var rec jsonlRecord
				if uErr := json.Unmarshal([]byte(line), &rec); uErr != nil {
					skipped++
					log.Printf("警告: JSONL %s 第 %d 行解析失败已跳过: %v", sourceName, lineNum, uErr)
				} else if ok := ingestJSONLRecord(&rec, builder, sourceIdx); ok {
					parsed++
				}
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			return parsed, skipped, fmt.Errorf("读取 JSONL %s 失败: %w", sourceName, rErr)
		}
	}
	return parsed, skipped, nil
}

func ingestJSONLRecord(rec *jsonlRecord, builder *dict.Builder, sourceIdx int) bool {
	// 1. 通用自定义 JSONL：包含 translation / translations 字段
	if rec.Translation != "" || len(rec.Translations) > 0 {
		builder.SetSource(sourceIdx, dict.SourceCustom)
		candidates := make([]string, 0, len(rec.Translations)+1)
		if rec.Translation != "" {
			candidates = append(candidates, rec.Translation)
		}
		candidates = append(candidates, rec.Translations...)
		meanings := dict.CleanMeanings(candidates)
		if len(meanings) == 0 {
			return false
		}

		word := strings.TrimSpace(rec.Word)
		simp := strings.TrimSpace(rec.Simplified)
		trad := strings.TrimSpace(rec.Traditional)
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

	// 2. Kaikki.org / Wiktextract En-Wiktionary 中文词条
	if len(rec.Senses) == 0 {
		return false
	}
	builder.SetSource(sourceIdx, dict.SourceKaikki)
	if rec.LangCode != "" && !strings.EqualFold(rec.LangCode, "zh") {
		return false
	}
	if strings.EqualFold(rec.Pos, "soft-redirect") {
		return false
	}

	word := strings.TrimSpace(rec.Word)
	if word == "" {
		return false
	}

	meanings := make([]string, 0, len(rec.Senses))
	for _, sense := range rec.Senses {
		// 跳过纯异体/软重定向跳转说明，避免污染英文释义。
		if len(sense.FormOf) > 0 || len(sense.AltOf) > 0 {
			continue
		}
		if hasAnyFoldTag(sense.Tags, "form-of", "alt-of", "no-gloss") {
			continue
		}
		gloss := lastNonEmpty(sense.Glosses)
		if gloss == "" {
			gloss = lastNonEmpty(sense.RawGlosses)
		}
		gloss = strings.TrimSpace(gloss)
		if gloss == "" || slices.Contains(meanings, gloss) {
			continue
		}
		meanings = append(meanings, gloss)
	}
	if len(meanings) == 0 {
		return false
	}

	var simpVariant, tradVariant string
	extraHeadwords := make([]string, 0, 2)
	for _, f := range rec.Forms {
		form := strings.TrimSpace(f.Form)
		if form == "" || form == word || !isValidChineseHeadwordForm(form, f.Tags) {
			continue
		}
		isSimp := hasAnyFoldTag(f.Tags, "simplified-chinese", "simplified")
		isTrad := hasAnyFoldTag(f.Tags, "traditional-chinese", "traditional")
		if isSimp && simpVariant == "" {
			simpVariant = form
		}
		if isTrad && tradVariant == "" {
			tradVariant = form
		}
		if !slices.Contains(extraHeadwords, form) {
			extraHeadwords = append(extraHeadwords, form)
		}
	}

	builder.Add(word, meanings...)
	for _, variant := range extraHeadwords {
		builder.Add(variant, meanings...)
	}

	if tradVariant != "" && simpVariant != "" && tradVariant != simpVariant {
		builder.RecordAliasHint(tradVariant, simpVariant)
	} else if simpVariant != "" && simpVariant != word {
		builder.RecordAliasHint(word, simpVariant)
	} else if tradVariant != "" && tradVariant != word {
		builder.RecordAliasHint(tradVariant, word)
	}

	return true
}

func isValidChineseHeadwordForm(form string, tags []string) bool {
	if !hasAnyFoldTag(tags, "simplified-chinese", "traditional-chinese", "simplified", "traditional") {
		return false
	}
	if hasAnyFoldTag(tags, "romanization", "pinyin", "zhuyin", "bopomofo", "wade-giles", "ipa", "table-tags", "inflection-template") {
		return false
	}
	hasHan := false
	for _, r := range form {
		if unicode.IsSpace(r) {
			return false
		}
		if unicode.Is(unicode.Han, r) {
			hasHan = true
		}
	}
	return hasHan
}

func hasAnyFoldTag(tags []string, targets ...string) bool {
	for _, tag := range tags {
		for _, target := range targets {
			if strings.EqualFold(tag, target) {
				return true
			}
		}
	}
	return false
}

func lastNonEmpty(items []string) string {
	for i := len(items) - 1; i >= 0; i-- {
		s := strings.TrimSpace(items[i])
		if s != "" {
			return s
		}
	}
	return ""
}
