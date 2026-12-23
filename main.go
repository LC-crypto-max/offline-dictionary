package main

import (
	"flag"
	"log"
	"net/http"
	"time"
)

func routes(d *dict) *http.ServeMux {
	mux := http.NewServeMux()
	//lookupHandler初始化同时取址
	handler := &lookupHandler{dict: d}
	mux.HandleFunc("GET /api/v1/lookup", handler.lookup)
	return mux
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "HTTP 监听地址")
	dictPath := flag.String("dict", "", "本地 CC-CEDICT 词库文件路径（留空时使用内置样例词典）")
	flag.Parse()

	var d *dict
	if *dictPath != "" {
		// 阶段 ⑥ 入口：加载真实词库失败时直接中止启动，避免把词库不可用误报为所有查询 404。
		loaded, err := loadCEDICTFile(*dictPath)
		if err != nil {
			log.Fatalf("加载词库失败 (%s): %v", *dictPath, err)
		}
		d = loaded
	} else {
		// 默认回退到内置样例词典，便于本地无词库时快速启动。
		d = newDict()
		d.add("苹果", "apple")
		d.add("光", "light", "ray", "brightness")
	}

	server := &http.Server{
		Addr:              *addr,
		Handler:           routes(d),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("启动离线词典服务，监听地址 %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
