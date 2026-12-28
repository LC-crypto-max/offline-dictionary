package main

import (
	"reflect"
	"testing"
)

func TestParseCEDICTLine(t *testing.T) {
	tc := []struct {
		name      string
		line      string
		wantEntry cedictEntry
		wantOK    bool
		iferr     bool
	}{
		{
			name: "标准词条与多词英文释义",
			line: "電腦 电脑 [dian4 nao3] /computer/ personal computer /",
			wantEntry: cedictEntry{
				Traditional: "電腦",
				Simplified:  "电脑",
				Pinyin:      "dian4 nao3",
				Meanings:    []string{"computer", "personal computer"},
			},
			wantOK: true,
			iferr:  false,
		},
		{
			name: "带首尾空白、Windows回车与空释义段",
			line: "  蘋果 苹果 [ping2 guo3] / apple / / / \r\n",
			wantEntry: cedictEntry{
				Traditional: "蘋果",
				Simplified:  "苹果",
				Pinyin:      "ping2 guo3",
				Meanings:    []string{"apple"},
			},
			wantOK: true,
			iferr:  false,
		},
		{
			name:   "空行跳过",
			line:   "",
			wantOK: false,
			iferr:  false,
		},
		{
			name:   "纯空白与制表符行跳过",
			line:   "   \t\r\n",
			wantOK: false,
			iferr:  false,
		},
		{
			name:   "井号注释行跳过",
			line:   "# CC-CEDICT comment line",
			wantOK: false,
			iferr:  false,
		},
		{
			name:   "坏行-缺失拼音括号",
			line:   "電腦 电脑 dian4 nao3 /computer/",
			wantOK: false,
			iferr:  true,
		},
		{
			name:   "坏行-括号顺序颠倒",
			line:   "電腦 电脑 ]dian4 nao3[ /computer/",
			wantOK: false,
			iferr:  true,
		},
		{
			name:   "坏行-词头数量不足",
			line:   "电脑 [dian4 nao3] /computer/",
			wantOK: false,
			iferr:  true,
		},
		{
			name:   "坏行-全空段释义",
			line:   "電腦 电脑 [dian4 nao3] /  /  /",
			wantOK: false,
			iferr:  true,
		},
	}

	for _, tt := range tc {
		t.Run(tt.name, func(t *testing.T) {
			got, ok, err := parseCEDICTLine(tt.line)

			// 第一关：检查 err 是否符合报错预期
			if (err != nil) != tt.iferr {
				t.Fatalf("parseCEDICTLine() err = %v, wantErr = %v", err, tt.iferr)
			}
			if tt.iferr {
				return
			}

			// 第二关：检查 ok 是否符合词条产出预期
			if ok != tt.wantOK {
				t.Fatalf("parseCEDICTLine() ok = %v, wantOK = %v", ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}

			// 第三关：深度比对结构体与切片内容
			if !reflect.DeepEqual(got, tt.wantEntry) {
				t.Errorf("parseCEDICTLine() got = %+v, want = %+v", got, tt.wantEntry)
			}
		})
	}
}
