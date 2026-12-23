package main

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
)

type ErrorResponse struct {
	//使用json工具+序列化，才能解析出小写
	Error string `json:"error"`
}
type LookupResponse struct {
	Word         string   `json:"word"`
	Translations []string `json:"translations"`
}

type lookupHandler struct {
	dict *dict
}

// 使用receive进行挂载，成为结构体函数
func (h *lookupHandler) lookup(w http.ResponseWriter, r *http.Request) {
	// 在这里接入你的查词逻辑和响应格式。
	//GO中的HTTP对象声明方法
	word := r.URL.Query().Get("word")
	//使用trimSpace去除首尾空白字符
	word = strings.TrimSpace(word)

	//条件语句不需要加小括号
	if word == "" {
		//统一方法调用，400状态码
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "word is empty"})
		return
	}
	//临时变量接收h的指针
	//temp := h.dict
	//两个变量res和ok接受结果，供下面使用
	res, ok := h.dict.find(word)

	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "word not found"})
		return
	}

	writeJSON(w, http.StatusOK, LookupResponse{Word: word, Translations: res})

}

// 此处interface类似最高的object，可接受任意对象
func writeJSON(w http.ResponseWriter, status int, data any) {
	//同类型的首部设置及写入
	w.Header().Set("content-type", "application/json; charset=utf-8")
	//写入首部
	w.WriteHeader(status)

	encoder := json.NewEncoder(w)
	//接收Encode返回的错误
	err := encoder.Encode(data)
	//此处是nil判空
	if err != nil {
		log.Printf("Encode 失败: %v", err)
	}
}
