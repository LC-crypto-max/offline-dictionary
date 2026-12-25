package server

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

const (
	contentTypeJSON    = "application/json; charset=utf-8"
	defaultLookupLimit = 1         // GET /api/v1/lookup 默认只返回最可能的 1 条释义
	maxAddBodyBytes    = 16 * 1024 // 单次新增释义请求体上限 16 KB
	maxPooledBufCap    = 64 * 1024
)

var (
	respWordEmpty    = []byte("{\"error\":\"word is empty\"}\n")
	respInvalidLimit = []byte("{\"error\":\"invalid limit, expected non-negative integer\"}\n")
	respWordNotFound = []byte("{\"error\":\"word not found\",\"hint\":\"可通过 POST /api/v1/lookup 提交 {\\\"word\\\":\\\"...\\\",\\\"translations\\\":[\\\"...\\\"]} 新增释义\"}\n")
	respUnauthorized = []byte("{\"error\":\"unauthorized\"}\n")
	respInvalidJSON  = []byte("{\"error\":\"invalid json body\"}\n")
	respBodyTooLarge = []byte("{\"error\":\"request body too large\"}\n")
	respTransEmpty   = []byte("{\"error\":\"translations is empty\"}\n")
	respPersistErr   = []byte("{\"error\":\"failed to persist translation\"}\n")
)

// ErrorResponse 表示统一错误 JSON 响应体。
type ErrorResponse struct {
	Error string `json:"error"`
	Hint  string `json:"hint,omitempty"`
}

// LookupResponse 表示查词与写入接口的统一成功响应体。
// Best 为综合相关性最高的最可能释义；Translations 按相关性降序排列并受 limit 截断。
type LookupResponse struct {
	Word         string   `json:"word"`
	Best         string   `json:"best"`
	Translations []string `json:"translations"`
}

// AddTranslationRequest 表示 POST /api/v1/lookup 请求体。
type AddTranslationRequest struct {
	Word         string   `json:"word"`
	Translation  string   `json:"translation"`
	Translations []string `json:"translations"`
}

// HealthResponse 表示 GET /healthz 响应体。
type HealthResponse struct {
	Status      string `json:"status"`
	Entries     int    `json:"entries"`
	Headwords   int    `json:"headwords"`
	CustomWords int    `json:"custom_words"`
	Sources     int    `json:"sources,omitempty"`
}

type lookupHandler struct {
	store      *dict.Store
	stats      dict.Stats
	writeToken string
}

var jsonBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 256)
		return &b
	},
}

func (h *lookupHandler) lookup(w http.ResponseWriter, r *http.Request) {
	rawWord, rawLimit, hasLimit := extractLookupParams(r.URL.RawQuery)
	word := strings.TrimSpace(rawWord)
	if word == "" {
		writeRawJSON(w, http.StatusBadRequest, respWordEmpty)
		return
	}

	limit := defaultLookupLimit
	if hasLimit {
		trimmed := strings.TrimSpace(rawLimit)
		if trimmed != "" {
			parsed, err := strconv.Atoi(trimmed)
			if err != nil || parsed < 0 {
				writeRawJSON(w, http.StatusBadRequest, respInvalidLimit)
				return
			}
			limit = parsed
		}
	}

	// 在栈缓冲中单遍收集 translations JSON 元素并捕获第 0 条作为 best，常规查询 0 堆分配。
	var trStack [512]byte
	trBuf := trStack[:0]
	var best string
	count := 0

	found := h.store.VisitMeaningsLimit(word, limit, func(tr string) {
		if count == 0 {
			best = tr
		} else {
			trBuf = append(trBuf, ',')
		}
		trBuf = appendJSONString(trBuf, tr)
		count++
	})

	if !found {
		// 精确查词未命中时，兜底启用基于自有词典的切词拼接翻译（仅对包含有效词条的多字句/短语生效）。
		translated, ok := h.store.TranslateFallback(word)
		if !ok {
			writeRawJSON(w, http.StatusNotFound, respWordNotFound)
			return
		}
		best = translated
		trBuf = appendJSONString(trBuf[:0], translated)
	}

	bufPtr := jsonBufPool.Get().(*[]byte)
	buf := (*bufPtr)[:0]

	buf = append(buf, `{"word":`...)
	buf = appendJSONString(buf, word)
	buf = append(buf, `,"best":`...)
	buf = appendJSONString(buf, best)
	buf = append(buf, `,"translations":[`...)
	buf = append(buf, trBuf...)
	buf = append(buf, "]}\n"...)

	writeRawJSON(w, http.StatusOK, buf)

	if cap(buf) <= maxPooledBufCap {
		*bufPtr = buf[:0]
		jsonBufPool.Put(bufPtr)
	}
}

func (h *lookupHandler) addTranslation(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeWrite(r) {
		writeRawJSON(w, http.StatusUnauthorized, respUnauthorized)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAddBodyBytes)
	var req AddTranslationRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeRawJSON(w, http.StatusRequestEntityTooLarge, respBodyTooLarge)
			return
		}
		writeRawJSON(w, http.StatusBadRequest, respInvalidJSON)
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeRawJSON(w, http.StatusBadRequest, respInvalidJSON)
		return
	}

	word := strings.TrimSpace(req.Word)
	if word == "" {
		writeRawJSON(w, http.StatusBadRequest, respWordEmpty)
		return
	}

	candidates := make([]string, 0, len(req.Translations)+1)
	if req.Translation != "" {
		candidates = append(candidates, req.Translation)
	}
	candidates = append(candidates, req.Translations...)

	cleaned := dict.CleanMeanings(candidates)
	if len(cleaned) == 0 {
		writeRawJSON(w, http.StatusBadRequest, respTransEmpty)
		return
	}

	merged, created, addedCount, err := h.store.AddCustomTranslation(word, cleaned)
	if err != nil {
		log.Printf("写入自定义释义失败: word=%q err=%v", word, err)
		writeRawJSON(w, http.StatusInternalServerError, respPersistErr)
		return
	}

	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	log.Printf("自定义释义已更新: word=%q created=%v added=%d total=%d", word, created, addedCount, len(merged))
	writeLookupResponse(w, status, word, merged)
}

func (h *lookupHandler) authorizeWrite(r *http.Request) bool {
	if h.writeToken == "" {
		return true
	}
	provided := strings.TrimSpace(r.Header.Get("X-API-Token"))
	if provided == "" {
		auth := r.Header.Get("Authorization")
		if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			provided = strings.TrimSpace(auth[7:])
		}
	}
	return len(provided) == len(h.writeToken) &&
		subtle.ConstantTimeCompare([]byte(provided), []byte(h.writeToken)) == 1
}

func (h *lookupHandler) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, HealthResponse{
		Status:      "ok",
		Entries:     h.stats.LinesParsed,
		Headwords:   h.store.Size(),
		CustomWords: h.store.CustomCount(),
		Sources:     h.stats.SourcesLoaded,
	})
}

// extractLookupParams 直接从 RawQuery 提取第一个 word 与 limit 参数，避免为每次查询分配 url.Values map。
func extractLookupParams(rawQuery string) (word string, limit string, hasLimit bool) {
	gotWord := false
	for rawQuery != "" {
		var part string
		if idx := strings.IndexByte(rawQuery, '&'); idx >= 0 {
			part = rawQuery[:idx]
			rawQuery = rawQuery[idx+1:]
		} else {
			part = rawQuery
			rawQuery = ""
		}
		if part == "" {
			continue
		}
		eq := strings.IndexByte(part, '=')
		var key, val string
		if eq >= 0 {
			key = part[:eq]
			val = part[eq+1:]
		} else {
			key = part
		}
		if strings.IndexByte(key, '%') >= 0 || strings.IndexByte(key, '+') >= 0 {
			unescapedKey, err := url.QueryUnescape(key)
			if err != nil {
				continue
			}
			key = unescapedKey
		}

		switch key {
		case "word":
			if !gotWord {
				gotWord = true
				word = unescapeFast(val)
			}
		case "limit":
			if !hasLimit {
				hasLimit = true
				limit = unescapeFast(val)
			}
		}
		if gotWord && hasLimit {
			break
		}
	}
	return word, limit, hasLimit
}

func unescapeFast(val string) string {
	if strings.IndexByte(val, '%') < 0 && strings.IndexByte(val, '+') < 0 {
		return val
	}
	unescaped, err := url.QueryUnescape(val)
	if err != nil {
		return ""
	}
	return unescaped
}

func writeLookupResponse(w http.ResponseWriter, status int, word string, translations []string) {
	bufPtr := jsonBufPool.Get().(*[]byte)
	buf := (*bufPtr)[:0]

	var best string
	if len(translations) > 0 {
		best = translations[0]
	}

	buf = append(buf, `{"word":`...)
	buf = appendJSONString(buf, word)
	buf = append(buf, `,"best":`...)
	buf = appendJSONString(buf, best)
	buf = append(buf, `,"translations":[`...)
	for i, tr := range translations {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, tr)
	}
	buf = append(buf, "]}\n"...)

	writeRawJSON(w, status, buf)

	if cap(buf) <= maxPooledBufCap {
		*bufPtr = buf[:0]
		jsonBufPool.Put(bufPtr)
	}
}

func writeRawJSON(w http.ResponseWriter, status int, payload []byte) {
	h := w.Header()
	h.Set("Content-Type", contentTypeJSON)
	h.Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(status)
	if _, err := w.Write(payload); err != nil {
		log.Printf("写入响应失败: %v", err)
	}
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("Encode 失败: %v", err)
	}
}

const hexDigits = "0123456789abcdef"

// appendJSONString 将字符串按 RFC 8259 规则编码并追加到 dst（含首尾双引号）。
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		if start < i {
			dst = append(dst, s[start:i]...)
		}
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0x0f])
		}
		start = i + 1
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}
