package server

import (
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

// Options 配置 HTTP 服务的鉴权与访问日志行为。
type Options struct {
	WriteToken string
	AccessLog  bool
}

// NewMux 注册离线查词服务的全部 HTTP 路由。
func NewMux(store *dict.Store, stats dict.Stats, opts Options) *http.ServeMux {
	mux := http.NewServeMux()
	h := &lookupHandler{
		store:      store,
		stats:      stats,
		writeToken: strings.TrimSpace(opts.WriteToken),
	}
	mux.HandleFunc("GET /api/v1/lookup", h.lookup)
	mux.HandleFunc("POST /api/v1/lookup", h.addTranslation)
	mux.HandleFunc("GET /healthz", h.healthz)
	return mux
}

// NewHandler 创建最终 HTTP Handler（按需挂载访问日志中间件）。
func NewHandler(store *dict.Store, stats dict.Stats, opts Options) http.Handler {
	mux := NewMux(store, stats, opts)
	if opts.AccessLog {
		return loggingMiddleware(mux)
	}
	return mux
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{
			ResponseWriter: w,
			status:         http.StatusOK,
		}
		next.ServeHTTP(rec, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, rec.status, time.Since(start).Round(time.Microsecond))
	})
}
