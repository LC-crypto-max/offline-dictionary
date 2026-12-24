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
	contentTypeJSON = "application/json; charset=utf-8"
	maxAddBodyBytes = 16 * 1024 // 单次新增释义请求体上限 16 KB
	maxPooledBufCap = 64 * 1024
)

var (
	respWordEmpty    = []byte("{\"error\":\"word is empty\"}\n")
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
type LookupResponse struct {
	Word         string   `json:"word"`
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
	word := strings.TrimSpace(extractWordParam(r.URL.RawQuery))
	if word == "" {
		writeRawJSON(w, http.StatusBadRequest, respWordEmpty)
		return
	}

	bufPtr := jsonBufPool.Get().(*[]byte)
	buf := (*bufPtr)[:0]

	buf = append(buf, `{"word":`...)
	buf = appendJSONString(buf, word)
	buf = append(buf, `,"translations":[`...)

	count := 0
	found := h.store.VisitMeanings(word, func(tr string) {
		if count > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, tr)
		count++
	})

	if !found {
		if cap(buf) <= maxPooledBufCap {
			*bufPtr = buf[:0]
			jsonBufPool.Put(bufPtr)
		}
		writeRawJSON(w, http.StatusNotFound, respWordNotFound)
		return
	}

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

// extractWordParam 直接从 RawQuery 提取第一个 word 参数值，避免为每次查询分配 url.Values map。
func extractWordParam(rawQuery string) string {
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
		if key != "word" {
			if strings.IndexByte(key, '%') < 0 && strings.IndexByte(key, '+') < 0 {
				continue
			}
			unescapedKey, err := url.QueryUnescape(key)
			if err != nil || unescapedKey != "word" {
				continue
			}
		}
		if strings.IndexByte(val, '%') < 0 && strings.IndexByte(val, '+') < 0 {
			return val
		}
		unescapedVal, err := url.QueryUnescape(val)
		if err != nil {
			return ""
		}
		return unescapedVal
	}
	return ""
}

func writeLookupResponse(w http.ResponseWriter, status int, word string, translations []string) {
	bufPtr := jsonBufPool.Get().(*[]byte)
	buf := (*bufPtr)[:0]

	buf = append(buf, `{"word":`...)
	buf = appendJSONString(buf, word)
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
