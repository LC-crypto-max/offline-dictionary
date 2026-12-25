package server

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

const (
	contentTypeJSON       = "application/json; charset=utf-8"
	contentTypePrometheus = "text/plain; version=0.0.4; charset=utf-8"
	defaultLookupLimit    = 1         // GET /api/v1/lookup 默认只返回最可能的 1 条释义
	defaultSuggestLimit   = 10        // GET /api/v1/suggest 默认返回 10 条前缀补全建议
	maxSuggestLimit       = 50        // GET /api/v1/suggest 单次上限
	maxBatchWords         = 100       // POST /api/v1/lookup/batch 单次批量查询词数上限
	maxAddBodyBytes       = 16 * 1024 // 单次新增释义请求体上限 16 KB
	maxBatchBodyBytes     = 64 * 1024 // 单次批量查询请求体上限 64 KB
	maxPooledBufCap       = 64 * 1024
)

var (
	respWordEmpty       = []byte("{\"error\":\"word is empty\"}\n")
	respQueryEmpty      = []byte("{\"error\":\"q is empty\"}\n")
	respInvalidLimit    = []byte("{\"error\":\"invalid limit, expected non-negative integer\"}\n")
	respInvalidSugLimit = []byte("{\"error\":\"invalid limit, expected positive integer\"}\n")
	respWordNotFound    = []byte("{\"error\":\"word not found\",\"hint\":\"可通过 POST /api/v1/lookup 提交 {\\\"word\\\":\\\"...\\\",\\\"translations\\\":[\\\"...\\\"]} 新增释义\"}\n")
	respCustomNotFound  = []byte("{\"error\":\"custom entry not found\"}\n")
	respUnauthorized    = []byte("{\"error\":\"unauthorized\"}\n")
	respReloadForbidden = []byte("{\"error\":\"admin reload requires WRITE_TOKEN to be configured\"}\n")
	respReloadNotImpl   = []byte("{\"error\":\"hot reload is not configured\"}\n")
	respInvalidJSON     = []byte("{\"error\":\"invalid json body\"}\n")
	respBodyTooLarge    = []byte("{\"error\":\"request body too large\"}\n")
	respBatchEmpty      = []byte("{\"error\":\"words is empty\"}\n")
	respBatchTooMany    = []byte("{\"error\":\"too many words in batch, maximum is 100\"}\n")
	respTransEmpty      = []byte("{\"error\":\"translations is empty\"}\n")
	respPersistErr      = []byte("{\"error\":\"failed to persist translation\"}\n")
	respInternalErr     = []byte("{\"error\":\"internal server error\"}\n")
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
	Fallback     bool     `json:"fallback,omitempty"`
}

// AddTranslationRequest 表示 POST /api/v1/lookup 请求体。
type AddTranslationRequest struct {
	Word         string   `json:"word"`
	Translation  string   `json:"translation"`
	Translations []string `json:"translations"`
}

// DeleteTranslationResponse 表示 DELETE /api/v1/lookup 成功响应体。
type DeleteTranslationResponse struct {
	Word         string `json:"word"`
	Deleted      bool   `json:"deleted"`
	RestoredBase bool   `json:"restored_base"`
}

// BatchLookupRequest 表示 POST /api/v1/lookup/batch 请求体。
type BatchLookupRequest struct {
	Words []string `json:"words"`
	Limit *int     `json:"limit,omitempty"`
}

// BatchLookupItem 表示批量查词结果中的单个条目。
type BatchLookupItem struct {
	Word         string   `json:"word"`
	Found        bool     `json:"found"`
	Best         string   `json:"best"`
	Translations []string `json:"translations"`
	Fallback     bool     `json:"fallback,omitempty"`
}

// BatchLookupResponse 表示 POST /api/v1/lookup/batch 响应体。
type BatchLookupResponse struct {
	Results []BatchLookupItem `json:"results"`
}

// SuggestResponse 表示 GET /api/v1/suggest 响应体。
type SuggestResponse struct {
	Query string            `json:"query"`
	Items []dict.Suggestion `json:"items"`
}

// HealthResponse 表示 GET /healthz 响应体。
type HealthResponse struct {
	Status        string `json:"status"`
	Entries       int    `json:"entries"`
	Headwords     int    `json:"headwords"`
	CustomWords   int    `json:"custom_words"`
	Sources       int    `json:"sources,omitempty"`
	Reloads       uint64 `json:"reloads,omitempty"`
	UptimeSeconds int64  `json:"uptime_seconds"`
}

// ReloadResponse 表示 POST /api/v1/admin/reload 响应体。
type ReloadResponse struct {
	Status      string `json:"status"`
	Entries     int    `json:"entries"`
	Headwords   int    `json:"headwords"`
	CustomWords int    `json:"custom_words"`
	Sources     int    `json:"sources"`
	Reloads     uint64 `json:"reloads"`
}

type lookupHandler struct {
	engine     *Engine
	writeToken string
	logger     *slog.Logger
}

var jsonBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 256)
		return &b
	},
}

func (h *lookupHandler) lookup(w http.ResponseWriter, r *http.Request) {
	h.engine.Metrics.LookupRequests.Add(1)

	rawWord, rawLimit, hasLimit := extractTwoParams(r.URL.RawQuery, "word", "limit")
	word := dict.CleanQuery(rawWord)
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

	snap := h.engine.Current()
	store := snap.Store

	// 条件缓存校验：基于词典代际号 + 写入版本号生成极轻量弱 ETag（~25 ns，零加密哈希开销）
	etag := formatWeakETag(snap.Generation, store.Revision(), word, limit)
	if matchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		h.engine.Metrics.NotModified.Add(1)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusNotModified)
		return
	}

	// 在栈缓冲中单遍收集 translations JSON 元素并捕获第 0 条作为 best，常规查询 0 堆分配。
	var trStack [512]byte
	trBuf := trStack[:0]
	var best string
	count := 0
	isFallback := false

	found := store.VisitMeaningsLimit(word, limit, func(tr string) {
		if count == 0 {
			best = tr
		} else {
			trBuf = append(trBuf, ',')
		}
		trBuf = appendJSONString(trBuf, tr)
		count++
	})

	if !found {
		translated, ok := store.TranslateFallback(word)
		if !ok {
			h.engine.Metrics.LookupMisses.Add(1)
			writeRawJSON(w, http.StatusNotFound, respWordNotFound)
			return
		}
		h.engine.Metrics.LookupFallbackHit.Add(1)
		isFallback = true
		best = translated
		trBuf = appendJSONString(trBuf[:0], translated)
	} else {
		h.engine.Metrics.LookupExactHits.Add(1)
	}

	bufPtr := jsonBufPool.Get().(*[]byte)
	buf := (*bufPtr)[:0]

	buf = append(buf, `{"word":`...)
	buf = appendJSONString(buf, word)
	buf = append(buf, `,"best":`...)
	buf = appendJSONString(buf, best)
	buf = append(buf, `,"translations":[`...)
	buf = append(buf, trBuf...)
	if isFallback {
		buf = append(buf, `],"fallback":true}`...)
		buf = append(buf, '\n')
	} else {
		buf = append(buf, "]}\n"...)
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	writeRawJSON(w, http.StatusOK, buf)

	if cap(buf) <= maxPooledBufCap {
		*bufPtr = buf[:0]
		jsonBufPool.Put(bufPtr)
	}
}

func (h *lookupHandler) batchLookup(w http.ResponseWriter, r *http.Request) {
	h.engine.Metrics.BatchRequests.Add(1)

	r.Body = http.MaxBytesReader(w, r.Body, maxBatchBodyBytes)
	var req BatchLookupRequest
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

	if len(req.Words) == 0 {
		writeRawJSON(w, http.StatusBadRequest, respBatchEmpty)
		return
	}
	if len(req.Words) > maxBatchWords {
		writeRawJSON(w, http.StatusBadRequest, respBatchTooMany)
		return
	}

	limit := defaultLookupLimit
	if req.Limit != nil {
		if *req.Limit < 0 {
			writeRawJSON(w, http.StatusBadRequest, respInvalidLimit)
			return
		}
		limit = *req.Limit
	}

	store := h.engine.Current().Store
	results := make([]BatchLookupItem, 0, len(req.Words))
	for _, raw := range req.Words {
		word := dict.CleanQuery(raw)
		if word == "" {
			results = append(results, BatchLookupItem{
				Word:         "",
				Found:        false,
				Translations: []string{},
			})
			continue
		}

		var translations []string
		found := store.VisitMeaningsLimit(word, limit, func(tr string) {
			translations = append(translations, tr)
		})
		if found {
			h.engine.Metrics.LookupExactHits.Add(1)
			var best string
			if len(translations) > 0 {
				best = translations[0]
			} else {
				translations = []string{}
			}
			results = append(results, BatchLookupItem{
				Word:         word,
				Found:        true,
				Best:         best,
				Translations: translations,
			})
			continue
		}

		if translated, ok := store.TranslateFallback(word); ok {
			h.engine.Metrics.LookupFallbackHit.Add(1)
			results = append(results, BatchLookupItem{
				Word:         word,
				Found:        true,
				Best:         translated,
				Translations: []string{translated},
				Fallback:     true,
			})
			continue
		}

		h.engine.Metrics.LookupMisses.Add(1)
		results = append(results, BatchLookupItem{
			Word:         word,
			Found:        false,
			Translations: []string{},
		})
	}

	writeJSON(w, http.StatusOK, BatchLookupResponse{Results: results})
}

func (h *lookupHandler) suggest(w http.ResponseWriter, r *http.Request) {
	h.engine.Metrics.SuggestRequests.Add(1)

	rawQ, rawLimit, hasLimit := extractTwoParams(r.URL.RawQuery, "q", "limit")
	query := dict.CleanQuery(rawQ)
	if query == "" {
		writeRawJSON(w, http.StatusBadRequest, respQueryEmpty)
		return
	}

	limit := defaultSuggestLimit
	if hasLimit {
		trimmed := strings.TrimSpace(rawLimit)
		if trimmed != "" {
			parsed, err := strconv.Atoi(trimmed)
			if err != nil || parsed <= 0 {
				writeRawJSON(w, http.StatusBadRequest, respInvalidSugLimit)
				return
			}
			limit = parsed
		}
	}
	if limit > maxSuggestLimit {
		limit = maxSuggestLimit
	}

	snap := h.engine.Current()
	store := snap.Store

	etag := formatWeakETag(snap.Generation, store.Revision(), "suggest:"+query, limit)
	if matchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		h.engine.Metrics.NotModified.Add(1)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusNotModified)
		return
	}

	items := store.Suggest(query, limit)
	if items == nil {
		items = []dict.Suggestion{}
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, http.StatusOK, SuggestResponse{
		Query: query,
		Items: items,
	})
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

	word := dict.CleanQuery(req.Word)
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

	store := h.engine.Current().Store
	merged, created, addedCount, err := store.AddCustomTranslation(word, cleaned)
	if err != nil {
		h.logger.Error("persist custom translation failed", slog.String("word", word), slog.Any("err", err))
		writeRawJSON(w, http.StatusInternalServerError, respPersistErr)
		return
	}

	h.engine.Metrics.CustomWrites.Add(1)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	h.logger.Info("custom translation updated",
		slog.String("word", word),
		slog.Bool("created", created),
		slog.Int("added", addedCount),
		slog.Int("total", len(merged)),
	)
	writeLookupResponse(w, status, word, merged)
}

func (h *lookupHandler) deleteTranslation(w http.ResponseWriter, r *http.Request) {
	if !h.authorizeWrite(r) {
		writeRawJSON(w, http.StatusUnauthorized, respUnauthorized)
		return
	}

	rawWord, _, _ := extractTwoParams(r.URL.RawQuery, "word", "")
	word := dict.CleanQuery(rawWord)
	if word == "" {
		writeRawJSON(w, http.StatusBadRequest, respWordEmpty)
		return
	}

	store := h.engine.Current().Store
	deleted, restoredBase, err := store.DeleteCustomTranslation(word)
	if err != nil {
		h.logger.Error("delete custom translation failed", slog.String("word", word), slog.Any("err", err))
		writeRawJSON(w, http.StatusInternalServerError, respPersistErr)
		return
	}
	if !deleted {
		writeRawJSON(w, http.StatusNotFound, respCustomNotFound)
		return
	}

	h.engine.Metrics.CustomDeletes.Add(1)
	h.logger.Info("custom translation deleted",
		slog.String("word", word),
		slog.Bool("restored_base", restoredBase),
	)
	writeJSON(w, http.StatusOK, DeleteTranslationResponse{
		Word:         word,
		Deleted:      true,
		RestoredBase: restoredBase,
	})
}

func (h *lookupHandler) reload(w http.ResponseWriter, r *http.Request) {
	// 安全边界：热重载涉及磁盘与内存重建，必须显式配置 WRITE_TOKEN 后才允许通过 HTTP 触发。
	if h.writeToken == "" {
		writeRawJSON(w, http.StatusForbidden, respReloadForbidden)
		return
	}
	if !h.authorizeWrite(r) {
		writeRawJSON(w, http.StatusUnauthorized, respUnauthorized)
		return
	}

	snap, err := h.engine.Reload()
	if err != nil {
		if errors.Is(err, ErrReloadNotConfigured) {
			writeRawJSON(w, http.StatusNotImplemented, respReloadNotImpl)
			return
		}
		h.logger.Error("hot reload failed", slog.Any("err", err))
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "reload failed: " + err.Error()})
		return
	}

	h.logger.Info("hot reload completed",
		slog.Int("sources", snap.Stats.SourcesLoaded),
		slog.Int("entries", snap.Stats.LinesParsed),
		slog.Int("headwords", snap.Store.Size()),
		slog.Int("custom_words", snap.Store.CustomCount()),
		slog.Uint64("reloads", h.engine.Reloads()),
	)
	writeJSON(w, http.StatusOK, ReloadResponse{
		Status:      "reloaded",
		Entries:     snap.Stats.LinesParsed,
		Headwords:   snap.Store.Size(),
		CustomWords: snap.Store.CustomCount(),
		Sources:     snap.Stats.SourcesLoaded,
		Reloads:     h.engine.Reloads(),
	})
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
	snap := h.engine.Current()
	writeJSON(w, http.StatusOK, HealthResponse{
		Status:        "ok",
		Entries:       snap.Stats.LinesParsed,
		Headwords:     snap.Store.Size(),
		CustomWords:   snap.Store.CustomCount(),
		Sources:       snap.Stats.SourcesLoaded,
		Reloads:       h.engine.Reloads(),
		UptimeSeconds: h.engine.UptimeSeconds(),
	})
}

func (h *lookupHandler) metrics(w http.ResponseWriter, _ *http.Request) {
	var buf bytes.Buffer
	buf.Grow(1536)
	h.engine.WritePrometheusMetrics(&buf)
	w.Header().Set("Content-Type", contentTypePrometheus)
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

// formatWeakETag 使用 FNV-1a 64-bit 结合快照代际与修改版本号生成弱 ETag，避免热路径加密哈希开销。
func formatWeakETag(gen, rev uint64, key string, limit int) string {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	h ^= uint64(limit)
	h *= prime64

	var b [48]byte
	buf := b[:0]
	buf = append(buf, `W/"`...)
	buf = strconv.AppendUint(buf, gen, 36)
	buf = append(buf, '-')
	buf = strconv.AppendUint(buf, rev, 36)
	buf = append(buf, '-')
	buf = strconv.AppendUint(buf, h, 16)
	buf = append(buf, '"')
	return string(buf)
}

func matchesIfNoneMatch(headerVal, etag string) bool {
	if headerVal == "" {
		return false
	}
	target := strings.TrimPrefix(etag, "W/")
	for headerVal != "" {
		var part string
		if idx := strings.IndexByte(headerVal, ','); idx >= 0 {
			part = headerVal[:idx]
			headerVal = headerVal[idx+1:]
		} else {
			part = headerVal
			headerVal = ""
		}
		part = strings.TrimSpace(part)
		if part == "*" || part == etag || strings.TrimPrefix(part, "W/") == target {
			return true
		}
	}
	return false
}

// extractTwoParams 直接从 RawQuery 提取最多两个指定参数值，避免为每次查询分配 url.Values map。
func extractTwoParams(rawQuery, key1, key2 string) (val1 string, val2 string, has2 bool) {
	has1 := false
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

		if key == key1 && !has1 {
			has1 = true
			val1 = unescapeFast(val)
		} else if key2 != "" && key == key2 && !has2 {
			has2 = true
			val2 = unescapeFast(val)
		}
		if has1 && (key2 == "" || has2) {
			break
		}
	}
	return val1, val2, has2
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
	_, _ = w.Write(payload)
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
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
