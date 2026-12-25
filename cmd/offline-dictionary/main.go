package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/LC-crypto-max/offline-dictionary/internal/codec"
	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
	"github.com/LC-crypto-max/offline-dictionary/internal/loader"
	"github.com/LC-crypto-max/offline-dictionary/internal/server"
)

const (
	defaultAddr           = "127.0.0.1:8080"
	defaultCustomDictPath = "data/custom_entries.jsonl"
	defaultMaxMeanings    = 20
	defaultLogFormat      = "text"
)

// version 可通过构建参数 -ldflags="-X main.version=v1.0.0" 注入。
var version = "dev"

// multiPathFlag 支持重复传参（-dict a -dict b）以及逗号分隔（-dict a,b）。
type multiPathFlag []string

func (m *multiPathFlag) String() string {
	return strings.Join(*m, ",")
}

func (m *multiPathFlag) Set(val string) error {
	for _, p := range loader.SplitPathList(val) {
		*m = append(*m, p)
	}
	return nil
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

func envIntOrDefault(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return parsed
}

func newLogger(format string) *slog.Logger {
	var handler slog.Handler
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		handler = slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	} else {
		handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	}
	logger := slog.New(handler)
	slog.SetDefault(logger)
	return logger
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "build":
			if err := runBuildCommand(os.Args[2:]); err != nil {
				slog.Error("离线编译词库失败", slog.Any("err", err))
				os.Exit(1)
			}
			return
		case "compact":
			if err := runCompactCommand(os.Args[2:]); err != nil {
				slog.Error("压缩自定义词库失败", slog.Any("err", err))
				os.Exit(1)
			}
			return
		case "query":
			if err := runQueryCommand(os.Args[2:]); err != nil {
				slog.Error("离线查词失败", slog.Any("err", err))
				os.Exit(1)
			}
			return
		case "inspect":
			if err := runInspectCommand(os.Args[2:]); err != nil {
				slog.Error("检查预编译索引失败", slog.Any("err", err))
				os.Exit(1)
			}
			return
		case "version", "-v", "--version":
			fmt.Printf("offline-dictionary %s\n", version)
			return
		case "serve":
			runServeCommand(os.Args[2:])
			return
		}
	}
	runServeCommand(os.Args[1:])
}

func runServeCommand(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)

	var dictFlags multiPathFlag
	addr := fs.String("addr", envOrDefault("ADDR", defaultAddr), "HTTP 监听地址（环境变量 ADDR）")
	fs.Var(&dictFlags, "dict", "静态词库路径，支持重复指定或逗号分隔，兼容 .odict/.odict.gz/.u8/.zip/.jsonl/.jsonl.gz/.tsv/.csv（环境变量 DICT_PATH）")
	dictDir := fs.String("dict-dir", envOrDefault("DICT_DIR", ""), "静态词库目录，按文件名字典序叠加加载，可用 10-/50-/80- 前缀控制优先级（环境变量 DICT_DIR）")
	customDictFlag := fs.String("custom-dict", envOrDefault("CUSTOM_DICT_PATH", defaultCustomDictPath), "用户运行期新增释义的本地增量 JSONL 路径（环境变量 CUSTOM_DICT_PATH）")
	maxMeanings := fs.Int("max-meanings", envIntOrDefault("MAX_MEANINGS", defaultMaxMeanings), "多词库合并时单个词头保留的最大释义数，0 表示不限制（环境变量 MAX_MEANINGS）")
	writeToken := fs.String("write-token", envOrDefault("WRITE_TOKEN", ""), "可选写接口与热重载令牌；留空时 POST/DELETE 免鉴权且禁用 HTTP 热重载（环境变量 WRITE_TOKEN）")
	accessLog := fs.Bool("access-log", envBoolOrDefault("ACCESS_LOG", false), "是否输出每条 HTTP 请求结构化访问日志（环境变量 ACCESS_LOG）")
	logFormat := fs.String("log-format", envOrDefault("LOG_FORMAT", defaultLogFormat), "日志输出格式：text 或 json（环境变量 LOG_FORMAT）")

	_ = fs.Parse(args)
	logger := newLogger(*logFormat)

	explicitPaths := []string(dictFlags)
	if len(explicitPaths) == 0 {
		explicitPaths = loader.SplitPathList(os.Getenv("DICT_PATH"))
	}

	loadSnapshot := func() (*dict.Store, dict.Stats, error) {
		loadStart := time.Now()
		sources, err := loader.ResolveSources(explicitPaths, *dictDir)
		if err != nil {
			return nil, dict.Stats{}, err
		}
		store, stats, err := loader.LoadSources(sources, loader.Options{MaxMeanings: *maxMeanings})
		if err != nil {
			return nil, dict.Stats{}, fmt.Errorf("加载静态词库失败 (%s): %w", strings.Join(sources, ", "), err)
		}
		customRecords, err := store.LoadCustomFile(*customDictFlag)
		if err != nil {
			return nil, dict.Stats{}, fmt.Errorf("加载自定义增量词库失败 (%s): %w", *customDictFlag, err)
		}
		stats.CustomRecords = customRecords
		stats.Headwords = store.Size()

		logger.Info("词库加载完成",
			slog.Int("sources", stats.SourcesLoaded),
			slog.String("paths", strings.Join(sources, ", ")),
			slog.Int("entries", stats.LinesParsed),
			slog.Int("headwords", stats.Headwords),
			slog.Int("meanings", store.Base().MeaningCount()),
			slog.Int("skipped_lines", stats.SkippedLines),
			slog.Int("custom_records", stats.CustomRecords),
			slog.String("custom_path", *customDictFlag),
			slog.Duration("elapsed", time.Since(loadStart).Round(time.Millisecond)),
		)
		return store, stats, nil
	}

	store, stats, err := loadSnapshot()
	if err != nil {
		logger.Error("服务启动失败", slog.Any("err", err))
		os.Exit(1)
	}

	engine := server.NewEngine(store, stats, loadSnapshot)
	opts := server.Options{
		WriteToken: *writeToken,
		AccessLog:  *accessLog,
		Logger:     logger,
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           server.NewHandlerFromEngine(engine, opts),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	reloadCh, stopReload := notifyReloadSignal()
	defer stopReload()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("启动离线词典服务",
			slog.String("version", version),
			slog.String("addr", srv.Addr),
			slog.Bool("access_log", opts.AccessLog),
			slog.Bool("write_auth", strings.TrimSpace(opts.WriteToken) != ""),
		)
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	for {
		select {
		case serveErr := <-errCh:
			if serveErr != nil {
				logger.Error("HTTP 服务异常退出", slog.Any("err", serveErr))
				os.Exit(1)
			}
			return
		case <-reloadCh:
			logger.Info("收到 SIGHUP 信号，开始零停机热重载词库...")
			snap, rErr := engine.Reload()
			if rErr != nil {
				logger.Error("SIGHUP 热重载失败，继续沿用旧词库", slog.Any("err", rErr))
				continue
			}
			logger.Info("SIGHUP 热重载成功",
				slog.Int("headwords", snap.Store.Size()),
				slog.Int("custom_words", snap.Store.CustomCount()),
				slog.Uint64("reloads", engine.Reloads()),
			)
		case <-ctx.Done():
			logger.Info("收到退出信号，开始优雅停机...")
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
				logger.Error("优雅停机失败", slog.Any("err", shutdownErr))
				os.Exit(1)
			}
			logger.Info("服务已安全退出")
			return
		}
	}
}

// runBuildCommand 将多个异构离线词库编译合并为紧凑 .odict(.gz)。
func runBuildCommand(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)

	var inputs multiPathFlag
	fs.Var(&inputs, "in", "输入词库文件（支持重复传参或逗号分隔，顺序即优先级）")
	inDir := fs.String("in-dir", "", "输入词库目录（按文件名字典序合并）")
	outPath := fs.String("out", "data/dictionary.odict", "输出预编译文件路径（支持 .odict 或 .odict.gz）")
	maxMeanings := fs.Int("max-meanings", defaultMaxMeanings, "单个词头保留的最大释义数，0 表示不限制")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*outPath) == "" {
		return errors.New("必须通过 -out 指定输出路径")
	}

	sources, err := loader.ResolveSources([]string(inputs), *inDir)
	if err != nil {
		return err
	}

	start := time.Now()
	store, stats, err := loader.LoadSources(sources, loader.Options{MaxMeanings: *maxMeanings})
	if err != nil {
		return err
	}

	writtenBytes, err := codec.SaveFile(*outPath, store.Base(), stats)
	if err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "离线编译完成: 输出=%s (%.2f MB) 来源=%d(%s) 有效词条=%d 索引词头=%d 释义数=%d 跳过坏行=%d 耗时=%s\n",
		*outPath, float64(writtenBytes)/(1024*1024), stats.SourcesLoaded, strings.Join(sources, ", "),
		stats.LinesParsed, store.Base().Size(), store.Base().MeaningCount(), stats.SkippedLines,
		time.Since(start).Round(time.Millisecond))
	return nil
}

// runCompactCommand 对本地 JSONL 自定义增量文件执行离线去重与墓碑清理。
func runCompactCommand(args []string) error {
	fs := flag.NewFlagSet("compact", flag.ContinueOnError)
	customPath := fs.String("custom-dict", envOrDefault("CUSTOM_DICT_PATH", defaultCustomDictPath), "需要去重压缩的自定义增量 JSONL 路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	before, after, err := dict.CompactCustomFile(*customPath)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "自定义词库压缩完成: 文件=%s 原记录=%d 压缩后唯一词头=%d\n", *customPath, before, after)
	return nil
}

// runQueryCommand 无需启动 HTTP 服务，直接在终端对本地词库执行查词或整句兜底验证。
func runQueryCommand(args []string) error {
	fs := flag.NewFlagSet("query", flag.ContinueOnError)

	var dictFlags multiPathFlag
	fs.Var(&dictFlags, "dict", "静态词库路径（可重复指定或逗号分隔）")
	dictDir := fs.String("dict-dir", envOrDefault("DICT_DIR", ""), "静态词库目录")
	customDictFlag := fs.String("custom-dict", "", "可选自定义增量 JSONL 路径")
	limit := fs.Int("limit", 1, "每个词头返回的释义数上限（0 表示全部）")
	maxMeanings := fs.Int("max-meanings", defaultMaxMeanings, "加载多源文本词库时的单条词头释义上限")

	if err := fs.Parse(args); err != nil {
		return err
	}
	queries := fs.Args()
	if len(queries) == 0 {
		return errors.New("请提供至少一个待查词语或句子，例如: offline-dictionary query -dict data/dictionary.odict.gz 苹果")
	}

	explicitPaths := []string(dictFlags)
	if len(explicitPaths) == 0 {
		explicitPaths = loader.SplitPathList(os.Getenv("DICT_PATH"))
	}
	sources, err := loader.ResolveSources(explicitPaths, *dictDir)
	if err != nil {
		return err
	}
	store, _, err := loader.LoadSources(sources, loader.Options{MaxMeanings: *maxMeanings})
	if err != nil {
		return err
	}
	if strings.TrimSpace(*customDictFlag) != "" {
		if _, err := store.LoadCustomFile(*customDictFlag); err != nil {
			return err
		}
	}

	for _, raw := range queries {
		word := dict.CleanQuery(raw)
		if word == "" {
			continue
		}
		var meanings []string
		found := store.VisitMeaningsLimit(word, *limit, func(tr string) {
			meanings = append(meanings, tr)
		})
		if found {
			fmt.Printf("%s => %s\n", word, strings.Join(meanings, " | "))
			continue
		}
		if translated, ok := store.TranslateFallback(word); ok {
			fmt.Printf("%s => [fallback] %s\n", word, translated)
			continue
		}
		fmt.Printf("%s => (not found)\n", word)
	}
	return nil
}

// runInspectCommand 流式校验 .odict(.gz) CRC32 完整性并输出二进制头统计信息。
func runInspectCommand(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	dictPath := fs.String("dict", "", "待检查的 .odict 或 .odict.gz 文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	target := strings.TrimSpace(*dictPath)
	if target == "" && fs.NArg() > 0 {
		target = strings.TrimSpace(fs.Arg(0))
	}
	if target == "" {
		return errors.New("必须指定 .odict 或 .odict.gz 文件路径，例如: offline-dictionary inspect data/dictionary.odict.gz")
	}

	info, err := codec.InspectFile(target)
	if err != nil {
		return err
	}
	fmt.Printf("file:       %s\n", target)
	fmt.Printf("format:     .odict v%d (gzip=%v)\n", info.Version, info.Compressed)
	fmt.Printf("file_size:  %.2f MB (%d bytes)\n", float64(info.FileSizeBytes)/(1024*1024), info.FileSizeBytes)
	fmt.Printf("arena_size: %.2f MB (%d bytes)\n", float64(info.ArenaBytes)/(1024*1024), info.ArenaBytes)
	fmt.Printf("sources:    %d\n", info.SourcesLoaded)
	fmt.Printf("entries:    %d\n", info.LinesParsed)
	fmt.Printf("headwords:  %d\n", info.Headwords)
	fmt.Printf("meanings:   %d\n", info.Meanings)
	fmt.Printf("crc32:      0x%08x (OK)\n", info.PayloadCRC32)
	return nil
}
