package main

import "net/http"

func lookup(w http.ResponseWriter, r *http.Request) {
	// 在这里接入你的查词逻辑和响应格式。
	w.WriteHeader(http.StatusNotImplemented)
}
