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

	"github.com/LC-crypto-max/offline-dictionary/internal/codec"
	"github.com/LC-crypto-max/offline-dictionary/internal/dict"
	"github.com/LC-crypto-max/offline-dictionary/internal/loader"
	"github.com/LC-crypto-max/offline-dictionary/internal/server"
)

const (
	defaultAddr           = "127.0.0.1:8080"
	defaultCustomDictPath = "data/custom_entries.jsonl"
	defaultMaxMeanings    = 20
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

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "build":
			if err := runBuildCommand(os.Args[2:]); err != nil {
				log.Fatalf("离线编译词库失败: %v", err)
			}
			return
		case "compact":
			if err := runCompactCommand(os.Args[2:]); err != nil {
				log.Fatalf("压缩自定义词库失败: %v", err)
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
	writeToken := fs.String("write-token", envOrDefault("WRITE_TOKEN", ""), "可选写接口令牌；留空免鉴权，配置后 POST /api/v1/lookup 需携带 X-API-Token 或 Bearer 令牌（环境变量 WRITE_TOKEN）")
	accessLog := fs.Bool("access-log", envBoolOrDefault("ACCESS_LOG", false), "是否输出每条 HTTP 请求访问日志（环境变量 ACCESS_LOG）")

	_ = fs.Parse(args)

	explicitPaths := []string(dictFlags)
	if len(explicitPaths) == 0 {
		explicitPaths = loader.SplitPathList(os.Getenv("DICT_PATH"))
	}

	sources, err := loader.ResolveSources(explicitPaths, *dictDir)
	if err != nil {
		log.Fatal(err)
	}

	loadStart := time.Now()
	store, stats, err := loader.LoadSources(sources, loader.Options{MaxMeanings: *maxMeanings})
	if err != nil {
		log.Fatalf("加载静态词库失败 (%s): %v", strings.Join(sources, ", "), err)
	}

	customRecords, err := store.LoadCustomFile(*customDictFlag)
	if err != nil {
		log.Fatalf("加载自定义增量词库失败 (%s): %v", *customDictFlag, err)
	}
	stats.CustomRecords = customRecords
	stats.Headwords = store.Size()

	log.Printf("词库加载完成: 来源数=%d(%s) 有效词条=%d 索引词头=%d 释义总数=%d 跳过坏行=%d 自定义增量=%d(%s) 耗时=%s",
		stats.SourcesLoaded, strings.Join(sources, ", "), stats.LinesParsed, stats.Headwords,
		store.Base().MeaningCount(), stats.SkippedLines, stats.CustomRecords, *customDictFlag,
		time.Since(loadStart).Round(time.Millisecond))

	opts := server.Options{
		WriteToken: *writeToken,
		AccessLog:  *accessLog,
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           server.NewHandler(store, stats, opts),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Printf("启动离线词典服务 (%s)，监听地址 %s（访问日志=%v 写鉴权=%v）", version, srv.Addr, opts.AccessLog, strings.TrimSpace(opts.WriteToken) != "")
		if serveErr := srv.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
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
		if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
			log.Fatalf("优雅停机失败: %v", shutdownErr)
		}
		log.Printf("服务已安全退出")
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

	log.Printf("离线编译完成: 输出=%s (%.2f MB) 来源=%d(%s) 有效词条=%d 索引词头=%d 释义数=%d 跳过坏行=%d 耗时=%s",
		*outPath, float64(writtenBytes)/(1024*1024), stats.SourcesLoaded, strings.Join(sources, ", "),
		stats.LinesParsed, store.Base().Size(), store.Base().MeaningCount(), stats.SkippedLines,
		time.Since(start).Round(time.Millisecond))
	return nil
}

// runCompactCommand 对本地 JSONL 自定义增量文件执行离线去重压缩。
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
	log.Printf("自定义词库压缩完成: 文件=%s 原记录=%d 压缩后唯一词头=%d", *customPath, before, after)
	return nil
}
