package main

import "strings"

// 在这里实现本地词库的读取与查询。
type dict struct {
	entries map[string][]string
}

// 指向dict的指针
func newDict() *dict {
	//新建实例并获取地址
	return &dict{
		entries: make(map[string][]string),
	}
}

// 考虑到后续新增单词以及新增词义
func (d *dict) add(word string, newMeanings ...string) {
	//学习使用comma-ok来判断key是否存在。
	if _, ok := d.entries[word]; !ok {
		//ok变量在这个if后就被丢弃，当ok为false才进入,此处初始化新的键（word）
		d.entries[word] = []string{}
	}
	//对切片中的每个元素进行枚举
	for _, newMeaning := range newMeanings {
		//进行newMeaning的格式清洗优化，跳过空值
		newMeaning = strings.TrimSpace(newMeaning)
		if newMeaning == "" {
			continue
		}

		//采用添加释义，而不是复用或者覆盖
		d.entries[word] = append(d.entries[word], newMeaning)
	}
}

func (d *dict) find(word string) ([]string, bool) {
	//沿用comma-ok，暂时不考虑空格等，因为在lookup中已处理
	res, ok := d.entries[word]
	return res, ok
}
