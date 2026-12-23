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
	flag.Parse()
	//此处需要依赖dictionary
	d := newDict()
	d.add("苹果", "apple")
	d.add("光", "light", "ray", "brightness")

	server := &http.Server{
		Addr:              *addr,
		Handler:           routes(d),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("启动离线词典服务，监听地址 %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
