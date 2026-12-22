package stream

import (
	"regexp"
	"strings"
	"unicode"
)

// =============================================================================
// VLM 描述清洗 (2026-10-27, bug #vlm-description-repetition-loop)
//
// =============================================================================
//
// 现象 (生产实测):
//
//	告警 message 出现**整句循环重复**, 例如:
//	  "画面显示一名男子在街道上与另一名男子发生冲突,两名男子均手持手枪,
//	   显示该名男子可能是一名警员。两名男子手持手枪,表示他们可能正在采取行动
//	   或采取预防措施。两名男子手持手枪,表示他们可能正在采取行动或采取预防措施。
//	   …"  (同一句重复 13 次, 全文 432 字符)
//
//	更极端的退化 (实测):
//	  "画面中,一名男子站在街道旁,手持警棍,手持手枪,手持手机,手持手电筒,
//	   手持防弹弓,手持防弹药,手持防弹药,手持防弹药,手持防弹药,…" (循环几十次)
//
// 实测分布 (抽样 100 条告警):
//
//	13% 的告警 message 含重复句; 长度 p50=156 / p90=399 / max=438 字符
//
// =============================================================================
//
// 根因 (模型侧):
//
//	vision-taskd 的 VLM 文本模型是 fastvlm-text-0.5B-Q4_1.gguf (0.5B, Q4 量化).
//	task spec 里 **只有** max_tokens=256 和 prompt, 没有 repetition_penalty /
//	no_repeat_ngram_size / temperature / top_p —— 即采样退化为**纯贪心解码**.
//
//	贪心解码 + 0.5B 小模型 ⇒ 一旦某句话被选中, 下一个 token 继续选它
//	(每个 token 的 argmax 都是同一个局部最优), 于是形成 self-reinforcing loop.
//	"两名男子手持手枪,表示他们可能正在采取行动" 正是这种局部最优的复读.
//
//	为什么不能用"截断"解决:
//	  截断只砍掉尾巴, 仍会留下 5~10 句复读, 用户看到的仍是垃圾.
//
//	为什么不能靠调 max_tokens 解决:
//	  治标不治本 —— 复读长度与 max_tokens 成正比, 只是把问题推后.
//
//	正确的修法 (本文件):
//	  在**进入数据库之前**做去重清洗, 把复读折叠掉.
//
// 为什么在 Worker 侧做 (而不是 Hub 侧):
//
//	1. Worker 是 VLM 描述的**唯一入口** —— 所有 alarm.enriched 都要经过
//	   streamEventHandler.OnAlarmEnriched. 在这里清洗, 一次覆盖全部下游:
//	   SQLite 告警表 / Qdrant / CEL 规则评估 / 上报 Hub.
//	2. CEL 规则若基于 description 判定, 复读文本会让 description.contains(...)
//	   的语义被复读噪声干扰 —— 清洗后 CEL 判定更准.
//	3. Hub 侧清洗只能修 UI 显示, 库里仍是脏数据, 历史数据无法回溯修复.
//
// =============================================================================

// vlmSentenceSplitRe 按中文/英文句末标点切句, 保留标点.
//
//	注意: 不能用 strings.Split 按 "。" 切后再拼回 —— 那会丢掉标点,
//	导致重组后的文本标点丢失. 这里用正则一次性切分并保留分隔符.
var vlmSentenceSplitRe = regexp.MustCompile(`[^。！？!?\n]+[。！？!?\n]*`)

// sanitizeVLMDescription 清洗 VLM 描述, 去除复读/循环段落.
//
// 处理规则 (按顺序):
//
//  1. 归一化空白: 连续空格/制表符 → 单空格; 行首尾空白去除.
//  2. 切句去重: 逐句比较, 同一句**连续**出现 2 次及以上时只保留 1 次.
//  3. 单句内部去重: 形如 "A,B,C,A,B,C,A,B,C" 的短片段循环,
//     若某个子串重复 >= 3 次, 折叠为 1 次.
//  4. 长度兜底: 若清洗后仍超长 (超过 maxRunes), 截断并加省略号.
//
// 为什么是"连续重复"而不是"全局重复":
//
//	真实描述里可能合法地两次提到同一物体 (如"一名男子...另一名男子...两名男子...").
//	但**连续**出现完全相同的整句几乎必然是解码 loop —— 这是安全的判据.
//
//	例: "男子站着。男子站着。男子坐着。" → 前两句连续相同 → 折叠为一句.
//
// 参数 maxRunes: 清洗后的最大字符数; <=0 表示不限制.
func sanitizeVLMDescription(desc string, maxRunes int) string {
	if strings.TrimSpace(desc) == "" {
		return ""
	}

	// --- 1. 空白归一化 ---
	desc = stripControlChars(desc)
	desc = strings.ReplaceAll(desc, "\r\n", "\n")
	desc = strings.ReplaceAll(desc, "\t", " ")
	// 连续空格压成一个 (但保留换行, 换行是 VLM 的分段语义)
	lines := strings.Split(desc, "\n")
	for i, ln := range lines {
		lines[i] = strings.Join(strings.Fields(ln), " ")
	}
	desc = strings.Join(lines, "\n")
	desc = strings.TrimSpace(desc)
	if desc == "" {
		return ""
	}

	// --- 2. 连续整句去重 ---
	sents := vlmSentenceSplitRe.FindAllString(desc, -1)
	if len(sents) == 0 {
		sents = []string{desc}
	}

	kept := make([]string, 0, len(sents))
	for _, s := range sents {
		norm := normalizeForCompare(s)
		if norm == "" {
			// 纯标点/纯空白的句子 (如 "。", "，，，") —— 直接丢弃,
			// 否则清洗后仍会残留一串无意义标点.
			continue
		}
		// 与上一句比较: 连续相同 → 丢弃
		if len(kept) > 0 && normalizeForCompare(kept[len(kept)-1]) == norm {
			continue
		}
		kept = append(kept, strings.TrimSpace(s))
	}
	// 若全部句子都被判为连续重复 (极端情况), 至少保留第一句
	if len(kept) == 0 {
		for _, s := range sents {
			if normalizeForCompare(s) != "" {
				kept = []string{strings.TrimSpace(s)}
				break
			}
		}
	}
	if len(kept) == 0 {
		return ""
	}

	result := strings.Join(kept, "")

	// --- 3. 单句内部短片段循环折叠 ---
	result = collapseInternalRepeats(result)

	// --- 4. 长度兜底 ---
	if maxRunes > 0 && len([]rune(result)) > maxRunes {
		runes := []rune(result)
		result = string(runes[:maxRunes]) + "…"
	}

	return result
}

// normalizeForCompare 归一化句子用于比较:
//
//	去掉所有空白字符和标点, 只留实义字符.
//
//	这样 "男子站着。" 与 "男子站着" 会被判为相同 (标点差异不应算不同句).
func normalizeForCompare(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '。', '，', ',', '、', '；', ';', '：', ':', '！', '!', '？', '?',
			'“', '”', '"', '\'', '‘', '’', '(', ')', '（', '）', '【', '】', '…', '-', '—':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// collapseInternalRepeats 折叠单句内部的短片段循环.
//
//	实测退化案例:
//	  "手持警棍,手持手枪,手持手机,手持手电筒,手持防弹弓,手持防弹药,手持防弹药,…"
//
//	这类不是"整句重复", 而是"逗号分隔的短语片段"在循环.
//
//	算法: 对每个逗号分隔的短语, 找出它的**周期** —— 即最小的 p, 使得
//	从某个位置起, 短语序列以 p 为周期重复. 找到后折叠为 1 个周期.
//
//	安全边界: 只有当重复次数 >= 3 时才折叠 —— 2 次可能是巧合
//	(如 "一名男子,另一名男子" 是正常表达).
func collapseInternalRepeats(s string) string {
	// 只在有逗号的句子上做 (无逗号基本不会片段循环)
	if !strings.ContainsAny(s, "，,、") {
		return s
	}

	// 保留分隔符, 切成"片段 + 分隔符"的序列
	parts := splitKeepDelim(s)

	// 提取片段内容 (用于比较)
	fragments := make([]string, len(parts))
	for i, p := range parts {
		fragments[i] = strings.TrimSpace(normalizeForCompare(p))
	}

	// 从每个起点尝试找周期
	const minRepeat = 3
	changed := true
	for changed {
		changed = false
		for start := 0; start < len(fragments); start++ {
			if fragments[start] == "" {
				continue
			}
			// 尝试周期 p
			for p := 1; p*minRepeat <= len(fragments)-start; p++ {
				if !hasPeriod(fragments, start, p, minRepeat) {
					continue
				}
				// 折叠: 保留 [start, start+p) 一个周期, 丢弃后续重复
				newParts := make([]string, 0, len(parts))
				newParts = append(newParts, parts[:start+p]...)
				// 跳过被折叠掉的部分 (start+p 到 start+p*minRepeat)
				end := start + p*minRepeat
				// 保留 end 之后的内容 (可能还有别的模式)
				newParts = append(newParts, parts[end:]...)
				parts = newParts
				fragments = make([]string, len(parts))
				for i, p2 := range parts {
					fragments[i] = strings.TrimSpace(normalizeForCompare(p2))
				}
				changed = true
				break
			}
			if changed {
				break
			}
		}
	}

	return strings.Join(parts, "")
}

// hasPeriod 判断 fragments[start:] 是否以 p 为周期重复了至少 minRepeat 次.
func hasPeriod(fragments []string, start, p, minRepeat int) bool {
	if start+p*minRepeat > len(fragments) {
		return false
	}
	for k := 0; k < minRepeat; k++ {
		for j := 0; j < p; j++ {
			if fragments[start+k*p+j] != fragments[start+j] {
				return false
			}
		}
	}
	// 周期内的片段不能全是空的 (否则会把 "a,,,a,,," 这种也当周期, 无害但无意义)
	for j := 0; j < p; j++ {
		if fragments[start+j] == "" {
			return false
		}
	}
	return true
}

// splitKeepDelim 按中英文逗号/顿号切分, **保留**分隔符在结果里.
func splitKeepDelim(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	for _, r := range s {
		switch r {
		case '"', '\'', '“', '”':
			inQuote = !inQuote
			cur.WriteRune(r)
		case '，', ',', '、':
			cur.WriteRune(r)
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}
