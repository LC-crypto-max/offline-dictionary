package server

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
)

// ErrReloadNotConfigured 在未提供重载函数时调用 Reload 返回。
var ErrReloadNotConfigured = errors.New("reload function is not configured")

// ReloadFunc 用于在后台构建新词库实例并在成功后原子切换，失败时保留旧快照。
type ReloadFunc func() (*dict.Store, dict.Stats, error)

// Snapshot 表示某一时刻不可变的词典服务视图（词典存储 + 加载统计 + 代际号）。
type Snapshot struct {
	Store      *dict.Store
	Stats      dict.Stats
	Generation uint64
	LoadedAt   time.Time
}

// Metrics 使用纯标准库原子计数器记录运行期关键观测指标，零第三方依赖、零锁竞争。
type Metrics struct {
	LookupRequests    atomic.Uint64
	LookupExactHits   atomic.Uint64
	LookupFallbackHit atomic.Uint64
	LookupMisses      atomic.Uint64
	BatchRequests     atomic.Uint64
	SuggestRequests   atomic.Uint64
	CustomWrites      atomic.Uint64
	CustomDeletes     atomic.Uint64
	NotModified       atomic.Uint64
	ReloadErrors      atomic.Uint64
}

// Engine 封装支持零停机热重载（atomic.Pointer 原子切换）的词典服务引擎与观测指标。
type Engine struct {
	current   atomic.Pointer[Snapshot]
	reloadMu  sync.Mutex
	reloadFn  ReloadFunc
	reloads   atomic.Uint64
	startedAt time.Time
	Metrics   Metrics
}

// NewEngine 创建词典服务引擎。reloadFn 可为空（此时不支持热重载）。
func NewEngine(store *dict.Store, stats dict.Stats, reloadFn ReloadFunc) *Engine {
	if store == nil {
		store = dict.NewStore()
	}
	e := &Engine{
		reloadFn:  reloadFn,
		startedAt: time.Now(),
	}
	e.current.Store(&Snapshot{
		Store:      store,
		Stats:      stats,
		Generation: 1,
		LoadedAt:   e.startedAt,
	})
	return e
}

// Current 无锁获取当前生效的词典快照。
func (e *Engine) Current() *Snapshot {
	return e.current.Load()
}

// Reloads 返回成功热重载的累计次数。
func (e *Engine) Reloads() uint64 {
	return e.reloads.Load()
}

// UptimeSeconds 返回进程启动至今的运行秒数。
func (e *Engine) UptimeSeconds() int64 {
	secs := int64(time.Since(e.startedAt).Seconds())
	if secs < 0 {
		return 0
	}
	return secs
}

// Reload 串行执行后台全量加载并在成功后原子切换快照；若加载失败则保留旧快照继续提供服务。
func (e *Engine) Reload() (*Snapshot, error) {
	if e.reloadFn == nil {
		return nil, ErrReloadNotConfigured
	}

	e.reloadMu.Lock()
	defer e.reloadMu.Unlock()

	newStore, newStats, err := e.reloadFn()
	if err != nil {
		e.Metrics.ReloadErrors.Add(1)
		return nil, err
	}

	prev := e.current.Load()
	nextGen := uint64(1)
	if prev != nil {
		nextGen = prev.Generation + 1
	}

	next := &Snapshot{
		Store:      newStore,
		Stats:      newStats,
		Generation: nextGen,
		LoadedAt:   time.Now(),
	}
	e.current.Store(next)
	e.reloads.Add(1)
	return next, nil
}

// WritePrometheusMetrics 输出标准 Prometheus 文本格式观测指标（零外部依赖）。
func (e *Engine) WritePrometheusMetrics(w io.Writer) {
	snap := e.Current()
	var headwords, entries, customWords, sources int
	if snap != nil && snap.Store != nil {
		headwords = snap.Store.Size()
		entries = snap.Stats.LinesParsed
		customWords = snap.Store.CustomCount()
		sources = snap.Stats.SourcesLoaded
	}

	fmt.Fprintf(w, "# HELP offline_dictionary_uptime_seconds Process uptime in seconds.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_uptime_seconds gauge\n")
	fmt.Fprintf(w, "offline_dictionary_uptime_seconds %d\n", e.UptimeSeconds())

	fmt.Fprintf(w, "# HELP offline_dictionary_headwords Total indexed headwords (base + custom).\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_headwords gauge\n")
	fmt.Fprintf(w, "offline_dictionary_headwords %d\n", headwords)

	fmt.Fprintf(w, "# HELP offline_dictionary_entries Total parsed baseline dictionary entries.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_entries gauge\n")
	fmt.Fprintf(w, "offline_dictionary_entries %d\n", entries)

	fmt.Fprintf(w, "# HELP offline_dictionary_custom_words Active headwords in custom overlay.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_custom_words gauge\n")
	fmt.Fprintf(w, "offline_dictionary_custom_words %d\n", customWords)

	fmt.Fprintf(w, "# HELP offline_dictionary_sources Number of loaded static dictionary sources.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_sources gauge\n")
	fmt.Fprintf(w, "offline_dictionary_sources %d\n", sources)

	fmt.Fprintf(w, "# HELP offline_dictionary_reloads_total Total successful hot reloads.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_reloads_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_reloads_total %d\n", e.Reloads())

	fmt.Fprintf(w, "# HELP offline_dictionary_reload_errors_total Total failed hot reload attempts.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_reload_errors_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_reload_errors_total %d\n", e.Metrics.ReloadErrors.Load())

	fmt.Fprintf(w, "# HELP offline_dictionary_lookup_requests_total Total single-word lookup requests.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_lookup_requests_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_lookup_requests_total %d\n", e.Metrics.LookupRequests.Load())

	fmt.Fprintf(w, "# HELP offline_dictionary_lookup_hits_total Total lookup hits partitioned by match mode.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_lookup_hits_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_lookup_hits_total{mode=\"exact\"} %d\n", e.Metrics.LookupExactHits.Load())
	fmt.Fprintf(w, "offline_dictionary_lookup_hits_total{mode=\"fallback\"} %d\n", e.Metrics.LookupFallbackHit.Load())

	fmt.Fprintf(w, "# HELP offline_dictionary_lookup_misses_total Total lookup misses (404).\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_lookup_misses_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_lookup_misses_total %d\n", e.Metrics.LookupMisses.Load())

	fmt.Fprintf(w, "# HELP offline_dictionary_batch_requests_total Total batch lookup requests.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_batch_requests_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_batch_requests_total %d\n", e.Metrics.BatchRequests.Load())

	fmt.Fprintf(w, "# HELP offline_dictionary_suggest_requests_total Total prefix suggest requests.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_suggest_requests_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_suggest_requests_total %d\n", e.Metrics.SuggestRequests.Load())

	fmt.Fprintf(w, "# HELP offline_dictionary_custom_writes_total Total custom translation writes.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_custom_writes_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_custom_writes_total %d\n", e.Metrics.CustomWrites.Load())

	fmt.Fprintf(w, "# HELP offline_dictionary_custom_deletes_total Total custom override deletions.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_custom_deletes_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_custom_deletes_total %d\n", e.Metrics.CustomDeletes.Load())

	fmt.Fprintf(w, "# HELP offline_dictionary_cache_not_modified_total Total 304 Not Modified responses.\n")
	fmt.Fprintf(w, "# TYPE offline_dictionary_cache_not_modified_total counter\n")
	fmt.Fprintf(w, "offline_dictionary_cache_not_modified_total %d\n", e.Metrics.NotModified.Load())
}
