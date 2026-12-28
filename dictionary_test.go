package main

import (
	"slices"
	"testing"
)

func TestDictAdd(t *testing.T) {

	// 1. 创建词典实例
	dict1 := newDict()
	// 2. 添加单词和释义
	dict1.add("苹果", "apple")
	dict1.add("香蕉", "banana")
	dict1.add("考虑", "think")
	dict1.add("考虑", "consider")
	dict1.add("123", "")
	// 3. 获取添加后的数据
	//高度精炼的bool量ok,got是获取到这个键的value
	got, ok := dict1.entries["考虑"]
	// 4. 打印结果
	if !ok {
		t.Fatalf("期望存在该单词，实际未找到")
	}
	//此处类似java中的赋值语句
	t.Logf("实际结果: %q", got)
	// 5. 判断结果是否符合预期
	want := []string{
		"think",
		"consider",
	}
	//先判断长度是否符合
	if len(got) != 2 {
		t.Fatalf("期望收到2条，实际 %d条 : %q", len(got), got)
	}
	//再判断顺序是否符合
	if !slices.Equal(got, want) {
		t.Fatalf("期望翻译为%q,实际为%q", want, got)
	}

}

func TestDictFind(t *testing.T) {
	dict1 := newDict()
	dict1.add("苹果", "apple")
	dict1.add("123", "")
	//匿名结构体构造多组测试，用完即弃
	tc := []struct {
		name   string
		word   string
		want   []string
		wantOK bool
	}{
		{
			name:   "单条",
			word:   "苹果",
			want:   []string{"apple"},
			wantOK: true,
		},
		{
			name:   "无实际值",
			word:   "123",
			want:   []string{},
			wantOK: true,
		},
		{
			name:   "不存在",
			word:   "1234",
			want:   []string{},
			wantOK: false,
		},
	}
	//使用枚举进行多个测试实例的调用
	for _, tt := range tc {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := dict1.find(tt.word)
			if ok != tt.wantOK {
				t.Fatalf("查询 %q: 期望 ok=%v，实际 ok=%v", tt.word, tt.wantOK, ok)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("查询 %q: 期望 %q，实际 %q", tt.word, tt.want, got)
			}
		})
	}
}
