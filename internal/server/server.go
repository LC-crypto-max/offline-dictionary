package server

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

// Options 配置 HTTP 服务的鉴权、访问日志与结构化日志器行为。
type Options struct {
	WriteToken string
	AccessLog  bool
	Logger     *slog.Logger
}

// NewMux 注册离线查词服务的全部 HTTP 路由（兼容单快照构造方式）。
func NewMux(store *dict.Store, stats dict.Stats, opts Options) *http.ServeMux {
	return NewMuxFromEngine(NewEngine(store, stats, nil), opts)
}

// NewMuxFromEngine 基于支持热重载的 Engine 注册全部 HTTP 路由。
func NewMuxFromEngine(engine *Engine, opts Options) *http.ServeMux {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	mux := http.NewServeMux()
	h := &lookupHandler{
		engine:     engine,
		writeToken: strings.TrimSpace(opts.WriteToken),
		logger:     logger,
	}
	mux.HandleFunc("GET /api/v1/lookup", h.lookup)
	mux.HandleFunc("POST /api/v1/lookup", h.addTranslation)
	mux.HandleFunc("DELETE /api/v1/lookup", h.deleteTranslation)
	mux.HandleFunc("POST /api/v1/lookup/batch", h.batchLookup)
	mux.HandleFunc("GET /api/v1/suggest", h.suggest)
	mux.HandleFunc("POST /api/v1/admin/reload", h.reload)
	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("GET /metrics", h.metrics)
	return mux
}

// NewHandler 创建最终 HTTP Handler（兼容单快照构造，默认挂载 panic 恢复与可选访问日志中间件）。
func NewHandler(store *dict.Store, stats dict.Stats, opts Options) http.Handler {
	return NewHandlerFromEngine(NewEngine(store, stats, nil), opts)
}

// NewHandlerFromEngine 基于 Engine 创建最终 HTTP Handler，挂载 panic 恢复与可选结构化访问日志。
func NewHandlerFromEngine(engine *Engine, opts Options) http.Handler {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var handler http.Handler = NewMuxFromEngine(engine, opts)
	if opts.AccessLog {
		handler = loggingMiddleware(logger, handler)
	}
	return recoveryMiddleware(logger, handler)
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	bytes       int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if sr.wroteHeader {
		return
	}
	sr.status = code
	sr.wroteHeader = true
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	if !sr.wroteHeader {
		sr.WriteHeader(http.StatusOK)
	}
	n, err := sr.ResponseWriter.Write(p)
	sr.bytes += n
	return n, err
}

func recoveryMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{
			ResponseWriter: w,
			status:         http.StatusOK,
		}
		defer func() {
			if rv := recover(); rv != nil {
				logger.Error("HTTP handler panic recovered",
					slog.Any("panic", rv),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.String("stack", string(debug.Stack())),
				)
				if !rec.wroteHeader {
					writeRawJSON(rec, http.StatusInternalServerError, respInternalErr)
				}
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

var reqSeq atomic.Uint64

func loggingMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if reqID == "" || len(reqID) > 64 {
			reqID = "req-" + strconv.FormatUint(reqSeq.Add(1), 36)
		}
		w.Header().Set("X-Request-ID", reqID)

		rec := &statusRecorder{
			ResponseWriter: w,
			status:         http.StatusOK,
		}
		next.ServeHTTP(rec, r)
		logger.Info("http_request",
			slog.String("request_id", reqID),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Int("bytes", rec.bytes),
			slog.Int64("duration_us", time.Since(start).Microseconds()),
		)
	})
}
