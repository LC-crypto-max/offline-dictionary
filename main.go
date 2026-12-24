package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultAddr           = "127.0.0.1:8080"
	defaultCustomDictPath = "data/custom_entries.jsonl"
)

var defaultDictCandidates = []string{
	"data/cedict_ts.u8",
	"data/cedict_1_0_ts_utf-8_mdbg.zip",
}

type routeOptions struct {
	writeToken string
	accessLog  bool
}

func newMux(d *dict, stats loadStats, opts routeOptions) *http.ServeMux {
	mux := http.NewServeMux()
	handler := &lookupHandler{
		dict:       d,
		stats:      stats,
		writeToken: strings.TrimSpace(opts.writeToken),
	}
	mux.HandleFunc("GET /api/v1/lookup", handler.lookup)
	mux.HandleFunc("POST /api/v1/lookup", handler.addTranslation)
	mux.HandleFunc("GET /healthz", handler.healthz)
	return mux
}

func routes(d *dict, stats loadStats, opts routeOptions) http.Handler {
	mux := newMux(d, stats, opts)
	if opts.accessLog {
		return loggingMiddleware(mux)
	}
	return mux
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBoolOrDefault(key string, fallback bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return parsed
}

// resolveDictPath 解析词库路径：优先使用显式参数/环境变量，否则自动探测默认目录中的 .u8 或 .zip。
func resolveDictPath(explicit string) (string, error) {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		return explicit, nil
	}
	for _, candidate := range defaultDictCandidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("未指定词库路径，且默认位置 (%s) 下未找到词库文件，请通过 -dict 或 DICT_PATH 指定", strings.Join(defaultDictCandidates, " 或 "))
}

func main() {
	addr := flag.String("addr", envOrDefault("ADDR", defaultAddr), "HTTP 监听地址（也可通过环境变量 ADDR 配置）")
	dictFlag := flag.String("dict", envOrDefault("DICT_PATH", ""), "本地 CC-CEDICT 基线词库路径，支持 .u8 或 .zip（环境变量 DICT_PATH）")
	customDictFlag := flag.String("custom-dict", envOrDefault("CUSTOM_DICT_PATH", defaultCustomDictPath), "用户新增释义的本地增量 JSONL 路径（环境变量 CUSTOM_DICT_PATH）")
	writeToken := flag.String("write-token", envOrDefault("WRITE_TOKEN", ""), "可选写接口令牌；留空时免鉴权，配置后 POST /api/v1/lookup 需携带 X-API-Token 或 Bearer 令牌（环境变量 WRITE_TOKEN）")
	accessLog := flag.Bool("access-log", envBoolOrDefault("ACCESS_LOG", false), "是否输出每条 HTTP 请求访问日志（环境变量 ACCESS_LOG）")
	flag.Parse()

	dictPath, err := resolveDictPath(*dictFlag)
	if err != nil {
		log.Fatal(err)
	}

	loadStart := time.Now()
	d, stats, err := loadCEDICTFile(dictPath)
	if err != nil {
		log.Fatalf("加载基线词库失败 (%s): %v", dictPath, err)
	}

	customRecords, err := d.loadCustomFile(*customDictFlag)
	if err != nil {
		log.Fatalf("加载自定义词库失败 (%s): %v", *customDictFlag, err)
	}
	stats.CustomRecords = customRecords
	stats.Headwords = d.size()

	log.Printf("词库加载完成: 基线=%s 有效词条=%d 索引词头=%d 跳过坏行=%d 自定义增量=%d(%s) 耗时=%s",
		dictPath, stats.LinesParsed, stats.Headwords, stats.SkippedLines, stats.CustomRecords, *customDictFlag, time.Since(loadStart).Round(time.Millisecond))

	opts := routeOptions{
		writeToken: *writeToken,
		accessLog:  *accessLog,
	}

	server := &http.Server{
		Addr:              *addr,
		Handler:           routes(d, stats, opts),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("启动离线词典服务，监听地址 %s（访问日志=%v 写鉴权=%v）", server.Addr, opts.accessLog, strings.TrimSpace(opts.writeToken) != "")
		if serveErr := server.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			log.Fatalf("HTTP 服务异常退出: %v", serveErr)
		}
	case <-ctx.Done():
		log.Printf("收到退出信号，开始优雅停机...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
			log.Fatalf("优雅停机失败: %v", shutdownErr)
		}
		log.Printf("服务已安全退出")
	}
}
