package main

import (
	"flag"
	"log"
	"net/http"
	"time"
)

func routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/lookup", lookup)
	return mux
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "HTTP 监听地址")
	flag.Parse()

	server := &http.Server{
		Addr:              *addr,
		Handler:           routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("启动离线词典服务，监听地址 %s", server.Addr)
	log.Fatal(server.ListenAndServe())
}
