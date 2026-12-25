package dict

import (
	"math"
	"strings"
	"unicode"
)

const (
	// segmentMaxWordRunes 切词时单次匹配词典的最大汉字长度（覆盖绝大多数成语与长专业术语）。
	segmentMaxWordRunes = 12
	// segmentMaxInputRunes 句级兜底翻译的最大输入字符数，防止超长请求导致 DP 计算退化。
	segmentMaxInputRunes = 512
)

// SegmentToken 表示句子切分后的单个词元及其翻译结果。
type SegmentToken struct {
	Text        string
	Translation string
	Matched     bool
}

// SegmentAndTranslate 使用基于自有词典的 DAG + 动态规划最优路径对句子切词，并逐词查库拼接大致英文译文。
// 返回：拼接后的大致英文译文、切分词元列表、以及是否至少命中一个词典词条。
func (s *Store) SegmentAndTranslate(text string) (string, []SegmentToken, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil, false
	}

	runes := []rune(text)
	// 单字/单字符在精确查询已未命中，无需兜底切分。
	if len(runes) <= 1 || len(runes) > segmentMaxInputRunes {
		return "", nil, false
	}

	tokens := make([]SegmentToken, 0, len(runes)/2+1)
	matchedAny := false

	for i := 0; i < len(runes); {
		r := runes[i]

		// 1. 空白符跳过（拼接时由智能空格控制）
		if unicode.IsSpace(r) {
			i++
			continue
		}

		// 2. 连续汉字区间：使用自有词典执行 DAG + DP 最优切词
		if unicode.Is(unicode.Han, r) {
			j := i + 1
			for j < len(runes) && unicode.Is(unicode.Han, runes[j]) {
				j++
			}
			hanTokens, hits := s.segmentHanRun(runes[i:j])
			if hits > 0 {
				matchedAny = true
			}
			tokens = append(tokens, hanTokens...)
			i = j
			continue
		}

		// 3. 连续 ASCII 英文/数字词（如 "Go", "AI", "2026"）原样保留为一个词元
		if isASCIIWordRune(r) {
			j := i + 1
			for j < len(runes) && isASCIIWordRune(runes[j]) {
				j++
			}
			word := string(runes[i:j])
			tokens = append(tokens, SegmentToken{
				Text:        word,
				Translation: word,
				Matched:     false,
			})
			i = j
			continue
		}

		// 4. 标点或其他符号：将常见中文全角标点映射为英文标点
		mapped := mapPunctuation(r)
		tokens = append(tokens, SegmentToken{
			Text:        string(r),
			Translation: mapped,
			Matched:     false,
		})
		i++
	}

	if !matchedAny {
		return "", nil, false
	}

	joined := joinSegmentTokens(tokens)
	if joined == "" {
		return "", nil, false
	}
	return joined, tokens, true
}

// TranslateFallback 仅返回句子切分拼接后的大致英文译文，专供查词未命中兜底路径调用。
func (s *Store) TranslateFallback(text string) (string, bool) {
	translated, _, ok := s.SegmentAndTranslate(text)
	return translated, ok
}

// segmentHanRun 对连续汉字切片执行 DAG + 动态规划切词（类似 IK ik_smart：优先整词长匹配与更少词数）。
func (s *Store) segmentHanRun(runes []rune) ([]SegmentToken, int) {
	n := len(runes)
	if n == 0 {
		return nil, 0
	}

	const negInf = math.MinInt / 4
	dp := make([]int, n+1)
	prev := make([]int, n+1)
	matchedEdge := make([]bool, n+1)
	for i := 1; i <= n; i++ {
		dp[i] = negInf
	}

	for i := 0; i < n; i++ {
		if dp[i] == negInf {
			continue
		}

		maxEnd := i + segmentMaxWordRunes
		if maxEnd > n {
			maxEnd = n
		}

		singleMatched := false
		for end := i + 1; end <= maxEnd; end++ {
			cand := string(runes[i:end])
			if !s.Has(cand) {
				continue
			}
			if end == i+1 {
				singleMatched = true
			}
			sc := dp[i] + tokenEdgeScore(end-i)
			// 得分相同时偏向后缀切分（接近逆向最大匹配 RMM，在汉语中歧义准确率略高于正向）
			if sc >= dp[end] {
				dp[end] = sc
				prev[end] = i
				matchedEdge[end] = true
			}
		}

		// 若单字不在词典中，仍允许以高惩罚跨过该字，避免阻断后续词语切分
		if !singleMatched {
			sc := dp[i] - 40
			if sc > dp[i+1] {
				dp[i+1] = sc
				prev[i+1] = i
				matchedEdge[i+1] = false
			}
		}
	}

	// 回溯最优路径
	type span struct {
		start   int
		end     int
		matched bool
	}
	rev := make([]span, 0, n)
	for cur := n; cur > 0; {
		p := prev[cur]
		rev = append(rev, span{start: p, end: cur, matched: matchedEdge[cur]})
		cur = p
	}

	tokens := make([]SegmentToken, len(rev))
	hits := 0
	for i := range rev {
		sp := rev[len(rev)-1-i]
		w := string(runes[sp.start:sp.end])
		if sp.matched {
			if fnGloss, isFn := sentenceFunctionWords[w]; isFn {
				hits++
				tokens[i] = SegmentToken{
					Text:        w,
					Translation: fnGloss,
					Matched:     true,
				}
				continue
			}
			best, ok := s.BestMeaning(w)
			if ok && best != "" {
				hits++
				tokens[i] = SegmentToken{
					Text:        w,
					Translation: compactSentenceGloss(best),
					Matched:     true,
				}
				continue
			}
		}
		tokens[i] = SegmentToken{
			Text:        w,
			Translation: w,
			Matched:     false,
		}
	}
	return tokens, hits
}

// tokenEdgeScore 控制切词粒度偏好：
//   - 4+ 字长词/成语/专业术语 > 2+2 双字词组合 > 3+1 > 单字切分
func tokenEdgeScore(runeLen int) int {
	switch runeLen {
	case 1:
		return -8
	case 2:
		return 6
	case 3:
		return 16
	default:
		return runeLen*10 - 10
	}
}

// sentenceFunctionWords 仅在整句拼接时为极高频汉语虚词提供简洁连接译文（不影响单词查询结果）。
var sentenceFunctionWords = map[string]string{
	"的": "of",
	"在": "in",
	"了": "",
	"着": "",
	"过": "",
	"地": "",
	"得": "",
	"和": "and",
	"与": "and",
	"是": "is",
	"不": "not",
	"很": "very",
	"也": "also",
	"都": "all",
	"吗": "?",
	"呢": "",
	"吧": "",
}

// compactSentenceGloss 将单词级 best 释义轻度精简为更适合整句拼接的短译文：
//  1. 含分号多义项时取第一段主词（如 "cell phone; mobile phone" -> "cell phone"）
//  2. 若逗号后接长百科说明或汉字注释，仅保留逗号前核心译词（如 "Nanjing, sub-provincial city..." -> "Nanjing"）
//  3. 剥离括号补充说明（如 "(concept of) time" -> "time"）
//  4. 去掉动词不定式前缀 "to "（如 "to like" -> "like"）
func compactSentenceGloss(best string) string {
	orig := strings.TrimSpace(best)
	if orig == "" {
		return ""
	}

	s := orig
	if semi := strings.IndexByte(s, ';'); semi > 0 {
		s = strings.TrimSpace(s[:semi])
	}
	if comma := strings.IndexByte(s, ','); comma > 0 {
		rest := strings.TrimSpace(s[comma+1:])
		if len(rest) > 20 || containsHan(rest) || strings.HasPrefix(strings.ToLower(rest), "or ") {
			s = strings.TrimSpace(s[:comma])
		}
	}
	if stripped := strings.TrimSpace(stripParentheticals(s)); stripped != "" {
		s = strings.Join(strings.Fields(stripped), " ")
	}
	if len(s) > 3 && strings.EqualFold(s[:3], "to ") {
		if rest := strings.TrimSpace(s[3:]); rest != "" {
			s = rest
		}
	}
	s = strings.Trim(s, " ;,")
	if s == "" {
		return orig
	}
	return s
}

func isASCIIWordRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '_' || r == '-' || r == '+' || r == '#'
}

func mapPunctuation(r rune) string {
	switch r {
	case '，', '、':
		return ","
	case '。':
		return "."
	case '！':
		return "!"
	case '？':
		return "?"
	case '；':
		return ";"
	case '：':
		return ":"
	case '（':
		return "("
	case '）':
		return ")"
	case '“', '”', '「', '」', '『', '』':
		return `"`
	case '‘', '’':
		return "'"
	case '—', '–':
		return "-"
	default:
		return string(r)
	}
}

func isClosingPunct(s string) bool {
	switch s {
	case ",", ".", "!", "?", ";", ":", ")", "]", "}", "%":
		return true
	default:
		return false
	}
}

func isOpeningPunct(s string) bool {
	switch s {
	case "(", "[", "{":
		return true
	default:
		return false
	}
}

func joinSegmentTokens(tokens []SegmentToken) string {
	var sb strings.Builder
	prevNoTrailingSpace := true
	for _, tok := range tokens {
		piece := strings.TrimSpace(tok.Translation)
		if piece == "" {
			continue
		}
		if isClosingPunct(piece) {
			sb.WriteString(piece)
			prevNoTrailingSpace = false
			continue
		}
		if isOpeningPunct(piece) {
			if sb.Len() > 0 && !prevNoTrailingSpace {
				sb.WriteByte(' ')
			}
			sb.WriteString(piece)
			prevNoTrailingSpace = true
			continue
		}
		if sb.Len() > 0 && !prevNoTrailingSpace {
			sb.WriteByte(' ')
		}
		sb.WriteString(piece)
		prevNoTrailingSpace = false
	}
	return strings.TrimSpace(sb.String())
}
