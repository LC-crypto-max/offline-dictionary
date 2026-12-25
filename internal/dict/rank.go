package dict

import (
	"math/bits"
	"slices"
	"strings"
	"unicode"
)

// SourceKind 表示静态词库来源类别，用于多源合并时的权威权重分配。
type SourceKind int

const (
	SourceDefault SourceKind = iota
	SourceCustom             // 用户自定义 TSV / CSV / 通用 JSONL（最高静态权重）
	SourceCEDICT             // CC-CEDICT 精校基线
	SourceKaikki             // Kaikki.org En-Wiktionary 扩充词库
	SourceODict              // 已预编译的 .odict / .odict.gz
)

func sourceBaseBonus(kind SourceKind) int {
	switch kind {
	case SourceCustom:
		return 48
	case SourceCEDICT, SourceODict:
		return 20
	case SourceKaikki:
		return 14
	default:
		return 16
	}
}

// sourceSet 在前 64 个来源上只用位图，编号更大的来源按需记录。
// 同一来源的多个同义表达在合并时只算一票。
type sourceSet struct {
	mask  uint64
	extra map[int]struct{}
}

func (s *sourceSet) add(id int) {
	if id < 64 {
		s.mask |= uint64(1) << id
		return
	}
	if s.extra == nil {
		s.extra = make(map[int]struct{})
	}
	s.extra[id] = struct{}{}
}

func (s *sourceSet) merge(other sourceSet) {
	s.mask |= other.mask
	for id := range other.extra {
		s.add(id)
	}
}

func (s sourceSet) count() int {
	return bits.OnesCount64(s.mask) + len(s.extra)
}

type meaningCandidate struct {
	text         string
	exactKey     string
	coreKey      string
	sources      sourceSet
	bestSrcBonus int
	firstOrder   int
	isMetadata   bool
}

// stripInlineClassifier 剥离释义尾部内联的 CC-CEDICT 量词括号（如 "cell phone (CL:部[bu4])" -> "cell phone"）。
func stripInlineClassifier(s string) string {
	idx := strings.Index(s, "(CL:")
	if idx < 0 {
		idx = strings.Index(s, "(cl:")
	}
	if idx <= 0 {
		return s
	}
	closeIdx := strings.IndexByte(s[idx:], ')')
	if closeIdx < 0 {
		return s
	}
	before := strings.TrimSpace(s[:idx])
	after := strings.TrimSpace(s[idx+closeIdx+1:])
	if before == "" {
		return s
	}
	if after == "" {
		return before
	}
	return before + " " + after
}

// isNoiseMetadata 判断释义是否为非译文词典元数据（量词标记、异体字跳转、读音标注等）。
// 若词头存在正常英文释义，这些条目将在离线编译/加载阶段直接过滤掉；若词头仅有此类条目则保底保留。
func isNoiseMetadata(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)

	// 1. CC-CEDICT 量词与纯交叉引用前缀
	directPrefixes := []string{
		"cl:",
		"classifier:",
		"classifier for ",
		"variant of ",
		"old variant of ",
		"archaic variant of ",
		"ancient variant of ",
		"japanese variant of ",
		"erhua variant of ",
		"taiwan pr. ",
		"also pr. ",
		"pr. [",
		"also written ",
		"see also ",
		"used in ",
	}
	for _, p := range directPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}

	// 2. 含汉字或拼音标注的纯站内跳转说明（如 "see 某某[mou3 mou3]" / "abbr. for 人工智能[...]"）
	refPrefixes := []string{"see ", "same as ", "abbr. for ", "abbr. to ", "short for ", "bound form "}
	for _, p := range refPrefixes {
		if strings.HasPrefix(lower, p) && (containsHan(trimmed) || strings.ContainsRune(trimmed, '[')) {
			return true
		}
	}
	return false
}

// normalizeExactKey 用于同一词头内大小写/多空格去重（保留括号区分不同义项，如 "apple" 与 "Apple (American tech company)"）。
func normalizeExactKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// normalizeCoreKey 提取释义的核心英文概念，用于跨词库投票共识（剔除分号副释义、括号补充与冠词/不定式前缀）。
// 若包含专名/姓氏限定词则返回空串，避免专名错误蹭取普通词的跨库共识票。
func normalizeCoreKey(s string) string {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" || strings.HasPrefix(lower, "surname ") || hasProperNounQualifier(lower) {
		return ""
	}
	if semi := strings.IndexByte(lower, ';'); semi > 0 {
		lower = strings.TrimSpace(lower[:semi])
	}
	cleaned := stripParentheticals(lower)
	cleaned = strings.TrimSpace(cleaned)
	for _, prefix := range []string{"to ", "a ", "an ", "the "} {
		if strings.HasPrefix(cleaned, prefix) {
			cleaned = strings.TrimSpace(cleaned[len(prefix):])
			break
		}
	}
	cleaned = strings.Trim(cleaned, ".,;:!?\"'`()[]")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if cleaned == "" || containsHan(cleaned) {
		return ""
	}
	return cleaned
}

func stripParentheticals(s string) string {
	if !strings.ContainsAny(s, "()[]") {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	depthParen := 0
	depthBracket := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case '[':
			depthBracket++
		case ']':
			if depthBracket > 0 {
				depthBracket--
			}
		default:
			if depthParen == 0 && depthBracket == 0 {
				sb.WriteByte(s[i])
			}
		}
	}
	return sb.String()
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func hasProperNounQualifier(lower string) bool {
	if !strings.ContainsRune(lower, '(') {
		return false
	}
	qualifiers := []string{
		"company", "brand", "corporation", "inc.", "tech ", "province", "prefecture",
		"county", "district", "dynasty", "river", "mountain", "island", "emperor",
		"politician", "actor", "singer", "surname", "person", "place", "city", "town",
		"village", "state", "kingdom", "republic", "university", "newspaper", "magazine",
	}
	for _, q := range qualifiers {
		if strings.Contains(lower, q) {
			return true
		}
	}
	return false
}

func hasStylisticTag(lower string) bool {
	tags := []string{
		"(tw)", "(hk)", "(dialect)", "(coll.)", "(slang)", "(archaic)", "(literary)",
		"(old)", "(fig.)", "(idiom)", "(derog.)", "(euphem.)", "(onom.)", "(vulgar)",
		"(humble)", "(honorific)", "(loanword)", "(esp.", "(mostly", "(used ",
	}
	for _, tag := range tags {
		if strings.Contains(lower, tag) {
			return true
		}
	}
	return false
}

// scoreCandidate 综合多词库共识、来源权威、去噪/专名降权、简洁度与内置高频英文词规则打分。
func scoreCandidate(c *meaningCandidate, votes int) int {
	text := c.text
	lower := strings.ToLower(text)

	score := c.bestSrcBonus

	// 1. 多词库共识分：越多独立词库共同收录，越可能是公认核心释义。
	if votes > 1 {
		score += (votes - 1) * 30
	}

	// 2. 元数据兜底项强降权（正常情况下已被过滤，仅在词头全为元数据时兜底）。
	if c.isMetadata {
		score -= 60
	}

	// 3. 姓氏 / 专名 / 括号限定 / 方言或古义标签降权。
	if strings.HasPrefix(lower, "surname ") || strings.Contains(lower, "(surname)") {
		score -= 36
	}
	if hasProperNounQualifier(lower) {
		score -= 22
	}
	if strings.ContainsRune(text, '(') || strings.ContainsRune(text, '[') {
		score -= 10
	}
	if hasStylisticTag(lower) {
		score -= 10
	}
	if strings.Contains(lower, "sth") || strings.Contains(lower, "sb") {
		score -= 8
	}
	if containsHan(text) {
		score -= 22
	}

	// 4. 词缀残片降权（如 "re-", "-ism"）。
	if strings.HasPrefix(text, "-") || strings.HasSuffix(text, "-") {
		score -= 14
	}

	// 5. 常规小写开头释义微加分（避免普通词被专名首字母大写盖过，如 "apple" vs "Apple (...)"）。
	if len(text) > 0 && text[0] >= 'a' && text[0] <= 'z' {
		score += 8
	}

	// 6. 简洁度打分：按首段主释义词数评估，1~3 词的核心译文优于冗长百科释义。
	core := c.coreKey
	if core == "" {
		firstClause := text
		if semi := strings.IndexByte(firstClause, ';'); semi > 0 {
			firstClause = firstClause[:semi]
		}
		core = strings.ToLower(strings.TrimSpace(stripParentheticals(firstClause)))
	}
	words := strings.Fields(core)
	switch n := len(words); {
	case n == 1:
		score += 18
	case n == 2:
		score += 14
	case n == 3:
		score += 10
	case n <= 5:
		score += 4
	case n <= 8:
		score -= 4
	default:
		score -= 15
	}

	// 7. 内置常用英文词规则加权。
	score += commonEnglishBonus(words)

	return score
}

func commonEnglishBonus(words []string) int {
	if len(words) == 0 {
		return 0
	}
	if len(words) == 1 {
		w := strings.Trim(words[0], ".,;:!?\"'")
		if tier, ok := commonEnglishWords[w]; ok {
			if tier == 1 {
				return 18
			}
			return 11
		}
		return 0
	}
	if len(words) <= 3 {
		hits := 0
		for _, raw := range words {
			w := strings.Trim(raw, ".,;:!?\"'")
			if _, ok := commonEnglishWords[w]; ok {
				hits++
			}
		}
		if hits == len(words) {
			return 9
		}
		if hits > 0 {
			return 4
		}
	}
	return 0
}

// rankAndFilterCandidates 执行去噪过滤与综合打分排序，输出最终释义列表。
func rankAndFilterCandidates(cands []*meaningCandidate, maxMeanings int) []string {
	if len(cands) == 0 {
		return nil
	}
	if len(cands) == 1 {
		return []string{cands[0].text}
	}

	// 若存在至少一条非元数据释义，直接过滤掉 CL: / variant of / see also 等词典噪音。
	hasReal := false
	for _, c := range cands {
		if !c.isMetadata {
			hasReal = true
			break
		}
	}

	// 只聚合保留的候选，不修改原始投票，允许重复 Compact。
	coreSources := make(map[string]sourceSet, len(cands))
	for _, c := range cands {
		if c.coreKey == "" || (hasReal && c.isMetadata) {
			continue
		}
		group := coreSources[c.coreKey]
		group.merge(c.sources)
		coreSources[c.coreKey] = group
	}

	type scored struct {
		cand  *meaningCandidate
		score int
	}
	items := make([]scored, 0, len(cands))
	for _, c := range cands {
		if hasReal && c.isMetadata {
			continue
		}
		votes := c.sources.count()
		if c.coreKey != "" {
			votes = coreSources[c.coreKey].count()
		}
		items = append(items, scored{
			cand:  c,
			score: scoreCandidate(c, votes),
		})
	}

	slices.SortStableFunc(items, func(a, b scored) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		if a.cand.firstOrder < b.cand.firstOrder {
			return -1
		}
		if a.cand.firstOrder > b.cand.firstOrder {
			return 1
		}
		return 0
	})

	limit := len(items)
	if maxMeanings > 0 && limit > maxMeanings {
		limit = maxMeanings
	}
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, items[i].cand.text)
	}
	return out
}

// commonEnglishWords 内置高频常用英文核心词表（tier=1 核心极高频，tier=2 常见高频），
// 仅在离线编译/加载阶段参与打分排序。
var commonEnglishWords = map[string]uint8{
	// Tier 1: 最常用日常名词、动词、形容词、副词
	"time": 1, "year": 1, "people": 1, "person": 1, "way": 1, "day": 1, "man": 1, "woman": 1,
	"child": 1, "thing": 1, "world": 1, "life": 1, "hand": 1, "part": 1, "eye": 1, "place": 1,
	"work": 1, "job": 1, "week": 1, "case": 1, "point": 1, "government": 1, "company": 1, "number": 1,
	"group": 1, "problem": 1, "fact": 1, "water": 1, "fire": 1, "air": 1, "earth": 1, "wind": 1,
	"rain": 1, "snow": 1, "sun": 1, "moon": 1, "star": 1, "sky": 1, "sea": 1, "river": 1,
	"mountain": 1, "tree": 1, "flower": 1, "grass": 1, "forest": 1, "stone": 1, "gold": 1, "silver": 1,
	"iron": 1, "wood": 1, "paper": 1, "book": 1, "word": 1, "language": 1, "name": 1, "story": 1,
	"news": 1, "letter": 1, "music": 1, "song": 1, "art": 1, "color": 1, "sound": 1, "voice": 1,
	"light": 1, "night": 1, "morning": 1, "evening": 1, "today": 1, "tomorrow": 1, "yesterday": 1, "now": 1,
	"home": 1, "house": 1, "room": 1, "door": 1, "window": 1, "table": 1, "chair": 1, "bed": 1,
	"city": 1, "country": 1, "nation": 1, "state": 1, "village": 1, "street": 1, "road": 1, "bridge": 1,
	"school": 1, "university": 1, "teacher": 1, "student": 1, "class": 1, "study": 1, "learn": 1, "read": 1,
	"write": 1, "speak": 1, "talk": 1, "say": 1, "tell": 1, "ask": 1, "answer": 1, "listen": 1,
	"hear": 1, "see": 1, "look": 1, "watch": 1, "think": 1, "know": 1, "understand": 1, "remember": 1,
	"forget": 1, "believe": 1, "hope": 1, "want": 1, "need": 1, "like": 1, "love": 1, "hate": 1,
	"feel": 1, "happy": 1, "sad": 1, "angry": 1, "good": 1, "bad": 1, "great": 1, "best": 1,
	"new": 1, "old": 1, "young": 1, "big": 1, "large": 1, "small": 1, "little": 1, "long": 1,
	"short": 1, "high": 1, "tall": 1, "low": 1, "wide": 1, "deep": 1, "heavy": 1, "fast": 1,
	"quick": 1, "slow": 1, "hot": 1, "warm": 1, "cold": 1, "cool": 1, "hard": 1, "soft": 1,
	"strong": 1, "weak": 1, "rich": 1, "poor": 1, "clean": 1, "dirty": 1, "bright": 1, "dark": 1,
	"white": 1, "black": 1, "red": 1, "blue": 1, "green": 1, "yellow": 1, "true": 1, "real": 1,
	"right": 1, "wrong": 1, "same": 1, "different": 1, "important": 1, "easy": 1, "difficult": 1, "free": 1,
	"full": 1, "empty": 1, "open": 1, "close": 1, "start": 1, "begin": 1, "end": 1, "finish": 1,
	"stop": 1, "go": 1, "come": 1, "walk": 1, "run": 1, "fly": 1, "jump": 1, "sit": 1,
	"stand": 1, "sleep": 1, "eat": 1, "drink": 1, "cook": 1, "buy": 1, "sell": 1, "pay": 1,
	"give": 1, "take": 1, "get": 1, "make": 1, "do": 1, "use": 1, "find": 1, "keep": 1,
	"hold": 1, "put": 1, "bring": 1, "carry": 1, "send": 1, "move": 1, "turn": 1, "play": 1,
	"help": 1, "change": 1, "grow": 1, "develop": 1, "development": 1, "build": 1, "create": 1, "cut": 1,
	"break": 1, "hit": 1, "beat": 1, "fight": 1, "win": 1, "lose": 1, "live": 1, "die": 1,
	"family": 1, "father": 1, "mother": 1, "brother": 1, "sister": 1, "son": 1, "daughter": 1, "friend": 1,
	"king": 1, "queen": 1, "leader": 1, "doctor": 1, "worker": 1, "farmer": 1, "police": 1, "army": 1,
	"body": 1, "head": 1, "face": 1, "heart": 1, "mouth": 1, "ear": 1, "nose": 1, "foot": 1,
	"leg": 1, "arm": 1, "blood": 1, "health": 1, "food": 1, "rice": 1, "bread": 1, "meat": 1,
	"fish": 1, "egg": 1, "milk": 1, "tea": 1, "coffee": 1, "fruit": 1, "apple": 1, "orange": 1,
	"banana": 1, "vegetable": 1, "sugar": 1, "salt": 1, "oil": 1, "wine": 1, "dog": 1, "cat": 1,
	"bird": 1, "horse": 1, "cow": 1, "pig": 1, "sheep": 1, "chicken": 1, "dragon": 1, "animal": 1,
	"car": 1, "bus": 1, "train": 1, "plane": 1, "ship": 1, "boat": 1, "bicycle": 1, "phone": 1,
	"mobile": 1, "cell": 1, "computer": 1, "internet": 1, "network": 1, "system": 1, "data": 1, "code": 1,
	"software": 1, "program": 1, "machine": 1, "technology": 1, "science": 1, "power": 1, "energy": 1, "money": 1,
	"price": 1, "market": 1, "business": 1, "trade": 1, "bank": 1, "economy": 1, "law": 1, "rule": 1,
	"war": 1, "peace": 1, "history": 1, "culture": 1, "society": 1, "education": 1, "medicine": 1, "hospital": 1,
	"again": 1, "always": 1, "never": 1, "often": 1, "very": 1, "more": 1, "most": 1, "all": 1,
	"one": 1, "two": 1, "three": 1, "four": 1, "five": 1, "six": 1, "seven": 1, "eight": 1,
	"nine": 1, "ten": 1, "hundred": 1, "thousand": 1, "million": 1, "first": 1, "second": 1, "third": 1,
	"china": 1, "chinese": 1, "english": 1, "america": 1, "japan": 1, "spring": 1, "summer": 1, "autumn": 1,
	"winter": 1, "east": 1, "west": 1, "south": 1, "north": 1, "center": 1, "middle": 1, "top": 1,
	"bottom": 1, "left": 1, "front": 1, "back": 1, "inside": 1, "outside": 1, "up": 1, "down": 1,

	// Tier 2: 高频通用延伸词
	"service": 2, "product": 2, "project": 2, "plan": 2, "goal": 2, "result": 2, "reason": 2, "cause": 2,
	"effect": 2, "method": 2, "process": 2, "model": 2, "design": 2, "structure": 2, "function": 2, "feature": 2,
	"value": 2, "quality": 2, "level": 2, "standard": 2, "rate": 2, "speed": 2, "size": 2, "weight": 2,
	"length": 2, "height": 2, "area": 2, "space": 2, "distance": 2, "direction": 2, "position": 2, "form": 2,
	"shape": 2, "type": 2, "kind": 2, "sort": 2, "order": 2, "series": 2, "list": 2, "tableware": 2,
	"record": 2, "report": 2, "document": 2, "file": 2, "page": 2, "line": 2, "text": 2, "message": 2,
	"information": 2, "knowledge": 2, "experience": 2, "skill": 2, "ability": 2, "idea": 2, "thought": 2, "opinion": 2,
	"view": 2, "mind": 2, "spirit": 2, "soul": 2, "dream": 2, "memory": 2, "choice": 2, "decision": 2,
	"action": 2, "activity": 2, "event": 2, "meeting": 2, "party": 2, "game": 2, "sport": 2, "match": 2,
	"race": 2, "team": 2, "member": 2, "player": 2, "coach": 2, "customer": 2, "user": 2, "client": 2,
	"manager": 2, "boss": 2, "office": 2, "factory": 2, "shop": 2, "store": 2, "hotel": 2, "restaurant": 2,
	"park": 2, "garden": 2, "station": 2, "airport": 2, "port": 2, "ticket": 2, "trip": 2, "travel": 2,
	"journey": 2, "tour": 2, "map": 2, "guide": 2, "weather": 2, "climate": 2, "season": 2, "temperature": 2,
	"cloud": 2, "storm": 2, "thunder": 2, "ice": 2, "heat": 2, "smoke": 2, "dust": 2, "sand": 2,
	"soil": 2, "lake": 2, "ocean": 2, "island": 2, "beach": 2, "valley": 2, "hill": 2, "field": 2,
	"farm": 2, "plant": 2, "leaf": 2, "root": 2, "seed": 2, "branch": 2, "clothes": 2, "shirt": 2,
	"coat": 2, "dress": 2, "shoe": 2, "hat": 2, "bag": 2, "box": 2, "cup": 2, "glass": 2,
	"bottle": 2, "bowl": 2, "plate": 2, "knife": 2, "key": 2, "lock": 2, "clock": 2, "watchmaker": 2,
	"camera": 2, "picture": 2, "photo": 2, "film": 2, "movie": 2, "video": 2, "radio": 2, "television": 2,
	"screen": 2, "keyboard": 2, "mouse": 2, "server": 2, "database": 2, "memorycard": 2, "algorithm": 2, "intelligence": 2,
	"repeat": 2, "repetition": 2, "serious": 2, "importantance": 2, "growth": 2, "expand": 2, "increase": 2, "decrease": 2,
	"reduce": 2, "improve": 2, "support": 2, "protect": 2, "control": 2, "manage": 2, "provide": 2, "offer": 2,
	"accept": 2, "refuse": 2, "agree": 2, "decide": 2, "choose": 2, "compare": 2, "check": 2, "test": 2,
	"search": 2, "lookup": 2, "query": 2, "translate": 2, "translation": 2, "dictionary": 2, "meaning": 2, "definition": 2,
	"example": 2, "sentence": 2, "character": 2, "phrase": 2, "term": 2, "concept": 2, "theory": 2, "practice": 2,
	"research": 2, "experiment": 2, "analysis": 2, "solution": 2, "question": 2, "issue": 2, "error": 2, "mistake": 2,
	"success": 2, "failure": 2, "risk": 2, "safety": 2, "security": 2, "trust": 2, "respect": 2, "freedom": 2,
	"justice": 2, "equality": 2, "truth": 2, "beauty": 2, "nature": 2, "environment": 2, "resource": 2, "material": 2,
	"tool": 2, "device": 2, "equipment": 2, "engine": 2, "motor": 2, "battery": 2, "electricity": 2, "signal": 2,
	"wave": 2, "pressure": 2, "force": 2, "balance": 2, "limit": 2, "range": 2, "scope": 2, "scale": 2,
	"stage": 2, "phase": 2, "step": 2, "period": 2, "moment": 2, "minute": 2, "hour": 2, "month": 2,
	"century": 2, "future": 2, "past": 2, "present": 2, "modern": 2, "ancient": 2, "traditional": 2, "popular": 2,
	"common": 2, "normal": 2, "usual": 2, "special": 2, "simple": 2, "complex": 2, "clear": 2, "certain": 2,
	"possible": 2, "necessary": 2, "useful": 2, "effective": 2, "efficient": 2, "fastidious": 2, "safe": 2, "dangerous": 2,
	"healthy": 2, "sick": 2, "tired": 2, "busy": 2, "quiet": 2, "loud": 2, "sweet": 2, "bitter": 2,
	"sour": 2, "spicy": 2, "salty": 2, "fresh": 2, "dry": 2, "wet": 2, "thick": 2, "thin": 2,
	"flat": 2, "round": 2, "square": 2, "sharp": 2, "smooth": 2, "rough": 2, "cheap": 2, "expensive": 2,
	"beautiful": 2, "pretty": 2, "ugly": 2, "smart": 2, "clever": 2, "wise": 2, "kindly": 2, "brave": 2,
	"honest": 2, "polite": 2, "patient": 2, "careful": 2, "seriousness": 2, "active": 2, "positive": 2, "negative": 2,
	"public": 2, "private": 2, "local": 2, "national": 2, "international": 2, "global": 2, "general": 2, "specific": 2,
	"main": 2, "major": 2, "minor": 2, "basic": 2, "primary": 2, "central": 2, "final": 2, "total": 2,
	"whole": 2, "single": 2, "double": 2, "multiple": 2, "various": 2, "similar": 2, "equal": 2, "opposite": 2,
	"direct": 2, "indirect": 2, "natural": 2, "artificial": 2, "automatic": 2, "manual": 2, "offline": 2, "online": 2,
	"digital": 2, "electronic": 2, "smartphones": 2, "calculator": 2, "affection": 2, "fond": 2, "salary": 2, "income": 2,
}
