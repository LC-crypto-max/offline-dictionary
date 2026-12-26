package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// errNotImplemented 用于标记尚未实现的占位函数，实现完成后可移除。
var errNotImplemented = errors.New("cedict loader not implemented")

// cedictEntry 表示从 CC-CEDICT 单行文本解析出的结构化词条。
// 通用格式参考：繁体词头 简体词头 [pin1 yin1] /释义1/释义2/
type cedictEntry struct {
	Traditional string   // 繁体词头
	Simplified  string   // 简体词头
	Pinyin      string   // 拼音（首版接口暂不返回，可按需保留或忽略）
	Meanings    []string // 英文释义列表
}

// parseCEDICTLine 解析 CC-CEDICT 的单行文本（纯函数，不依赖文件 I/O，便于单元测试）。
//
// 返回值约定（3 种状态）：
//   - (entry, true, nil)  ：解析出一条有效词条
//   - (zero, false, nil)  ：应跳过的非词条行（例如空行、以 '#' 开头的注释行）
//   - (zero, false, err)  ：格式异常的坏行（由上层决定记录跳过还是中止加载）
func parseCEDICTLine(line string) (cedictEntry, bool, error) {
	// TODO(阶段⑤-1): 清理行首尾空白（注意 Windows CRLF 的 '\r'），空行与 '#' 注释行返回 (zero, false, nil)。
	// 清理首尾的空白（TrimSpace 会一并处理空格、\t、\r、\n）
	line = strings.TrimSpace(line)
	// 判断空行，或者是否以 "#" 开头
	if line == "" || strings.HasPrefix(line, "#") {
		return cedictEntry{}, false, nil
	}
	// TODO(阶段⑤-2): 拆出词头部分（繁体、简体）、方括号中的拼音 [..] 和斜杠包裹的释义 /.../。
	// 查找 '[' 和 ']' 的字节位置（找不到会返回 -1）
	openIdx := strings.IndexByte(line, '[')
	closeIdx := strings.IndexByte(line, ']')

	// 边界检查：防止找不到括号（-1）或右括号在左括号前面，避免下方切片越界 panic
	if openIdx == -1 || closeIdx == -1 || closeIdx <= openIdx {
		return cedictEntry{}, false, errors.New("invalid pinyin")
	}
	// 先截取 '[' 之前的安全区，避免对整行按空格切分把拼音和英文短语拆碎
	headpart := line[:openIdx]
	// 使用 Fields 按连续空白拆分，自动忽略首尾和多余空格
	head := strings.Fields(headpart)
	// 检查头部词条的数量是否恰好为 2（繁体 + 简体）
	if len(head) != 2 {
		return cedictEntry{}, false, errors.New("invalid headword")
	}
	// Fields 拆分后按索引取出繁体和简体
	traditional, simplified := head[0], head[1]
	// openIdx + 1 跳过 '[' 本身，切片左闭右开不包含 ']'
	pinyin := strings.TrimSpace(line[openIdx+1 : closeIdx])
	// 切分 ']' 之后的释义部分并清理首尾空白
	meaningspart := strings.TrimSpace(line[closeIdx+1:])
	// TODO(阶段⑤-3): 按 '/' 切分英文释义，清洗每条释义首尾空白并过滤空段；若无有效释义则返回格式错误。
	// 检测释义部分的 "/" 是否符合要求
	// [待修正 1] 这里 len(meaningspart) < 1 存在越界隐患：若输入只有一个 "/"，长度为 1 会通过检查，
	// 导致下一行 meaningspart[1 : 1-1] 即 [1:0] 触发 panic；成对斜杠长度至少为 2，应改为 < 2。
	if len(meaningspart) < 1 || !strings.HasPrefix(meaningspart, "/") || !strings.HasSuffix(meaningspart, "/") {
		return cedictEntry{}, false, errors.New("invalid meanings")
	}
	// 去掉最外层首尾两个 '/'，取出内部的真实释义部分
	inner := meaningspart[1 : len(meaningspart)-1]
	// 使用 "/" 切分各条释义
	raw := strings.Split(inner, "/")
	// 定义一个切片变量，用于收集清洗后的有效释义
	var meanings []string

	for _, m := range raw {
		clanned := strings.TrimSpace(m)

		if clanned != "" {
			meanings = append(meanings, clanned)
		}
	}
	// [待修正 2] 缺少空释义拦截：若遇到 "/// " 这类全空段，循环结束后 meanings 长度为 0，
	// 需要在组装结构体前判断 len(meanings) == 0 并返回格式错误，防止空释义进入词典索引。

	// TODO(阶段⑤-4): 返回组装好的 cedictEntry, true, nil。
	result := cedictEntry{
		Traditional: traditional,
		Simplified:  simplified,
		Pinyin:      pinyin,
		Meanings:    meanings,
	}

	return result, true, nil
}

// loadCEDICT 从任意 io.Reader 流式读取词库并构建内存词典 *dict。
// 接收 io.Reader 而不是文件路径，是为了方便在单元测试中用 strings.NewReader 传入虚构样例。
func loadCEDICT(r io.Reader) (*dict, error) {
	// TODO(阶段⑤-1): 使用 newDict() 初始化词典，并用 bufio.NewScanner(r) 逐行扫描。
	dic := newDict()

	lineScanner := bufio.NewScanner(r)
	// TODO(阶段⑤-2): 对每一行调用 parseCEDICTLine(line)：
	linenum := 0
	validline := 0
	//   - 若 err != nil：按你的策略决定是记录行号并跳过，还是直接返回错误中止。
	// Go 中用 for 条件替代 while；Scan() 返回 bool，读到新行返回 true，结束或出错返回 false
	for lineScanner.Scan() {
		linenum++
		line := lineScanner.Text()

		entry, parsed, err := parseCEDICTLine(line)
		// 必须先检查 err，再检查 !parsed，否则坏行（parsed 也为 false）会被当成注释行静默跳过
		// [待修正 3] 当前策略是打印并跳过；按开发文档建议，练习阶段遇到坏行最好直接 return nil, fmt.Errorf(...)
		// 带上行号 linenum 和 %w 包装底层 err 中止加载，方便定位也方便通过坏行单元测试。
		if err != nil {
			fmt.Printf("line %d: %v\n", linenum, err)
			continue
		}
		if !parsed {
			continue
		}
		// add 接收可变参数 ...string，需要用 entry.Meanings... 将切片展开传入
		// （注：若后续需要同时支持繁体查询，可在此判断 entry.Traditional != entry.Simplified 后再追加一次）
		dic.add(entry.Simplified, entry.Meanings...)
		validline++
		//   - 若 !ok：跳过注释行/空行。
		//   - 若 ok：按你的简繁索引与去重策略，调用 d.add(...) 写入内存词典。
	}
	// TODO(阶段⑤-3): 扫描循环结束后，务必检查 scanner.Err()，防止读取中途发生 I/O 错误被静默吞掉。
	// 使用 if 简短语句，Err() 是方法必须带括号，err 作用域仅限此 if 块
	if err := lineScanner.Err(); err != nil {
		return nil, err
	}
	// [待修正 4] errNotImplemented 是占位错误（完成后会删除），
	// 这里应改为用 errors.New(...) 返回语义明确的错误（如提示未加载到任何有效词条）。
	if validline == 0 {
		return nil, errNotImplemented
	}

	// TODO(阶段⑤-4): 返回构建完成的 *dict 与 nil。
	return dic, nil

}

// loadCEDICTFile 打开本地词库文件并委托 loadCEDICT 完成加载。
// 文件不存在、无权限或读取失败属于启动阶段错误，应原样返回给 main() 处理。
func loadCEDICTFile(path string) (*dict, error) {
	// TODO(阶段⑥-1): 使用 os.Open(path) 打开本地文件，失败时返回带路径上下文的错误。

	// TODO(阶段⑥-2): 使用 defer f.Close() 确保文件句柄释放。

	// TODO(阶段⑥-3): 调用 loadCEDICT(f) 并返回结果。

	_ = path
	return nil, errNotImplemented
}
