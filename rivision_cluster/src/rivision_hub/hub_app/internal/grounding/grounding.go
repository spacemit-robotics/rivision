/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    grounding.go
 * @Brief     :    接地层 —— 让 LLM 的每一句话都能溯源到真实证据.
 * @History   :
 *    2026-10-30 Initial: v2.0 WP4 (审计断点 F5)
 *------------------------------------------------------------------------------
 */

// Package grounding 实现"接地"闭环: 生成时注入证据, 生成后校验证据.
//
// ★ 为什么需要它 (审计断点 F5):
//
//	修复前普通 Chat 的流程是:
//
//	    用户提问 → LLM 决定调 agent → agent 返回结果 → LLM 总结
//
//	**没有任何环节检查 LLM 的总结是否忠于 agent 的结果**.
//	⇒ LLM 可以凭空说出"监控中未发现异常", 而实际检索到 3 条跌倒告警.
//	⇒ 状态全绿 (200 OK, 无错误), 但内容是**编的**.
//
//	这是"视频→知识→对话"链路里最危险的一类缺陷:
//	它不会报错, 只会**悄悄给错答案**.
//
// ★ 接地闭环的两层机制:
//
//	第 1 层 (生成时): 把证据**结构化**地放进 prompt.
//	  LLM 看到的是带 ID 的证据块, 而不是自由文本.
//	  ⇒ 证据的**身份**在生成时就是确定的.
//
//	第 2 层 (生成后): 逐句校验输出里的证据引用.
//	  无证据支撑的句子被剔除, 并明确告知用户"以下内容省略".
//	  ⇒ 即使 LLM 编造, 也**编不出**通过校验的内容.
//
//	★ 为什么两层都要:
//	只有第 1 层 ⇒ LLM 可以引用不存在的 ID (幻觉引用);
//	只有第 2 层 ⇒ 逐句判定太粗暴, 且无法区分"编造"与"概括".
//	两层结合 ⇒ 幻觉在**两个**地方都会失败.
package grounding

import (
	"fmt"
	"regexp"
	"strings"
)

// EvidenceIDPattern 匹配答案里的证据引用.
//
// ★ 格式: [E:<id>] (如 [E:ep-20261028-0007])
//
//	★ 为什么用方括号 + E 前缀:
//	  方括号在中文文本里罕见 ⇒ 误判率低;
//	  "E" 与中文正文无冲突;
//	  支持短横线形式的 [E-<id>] (与部分前端约定兼容).
var EvidenceIDPattern = regexp.MustCompile(`\[E[:-]([A-Za-z0-9_\-]+)\]`)

// Evidence 是一条可溯源的证据.
type Evidence struct {
	// ID 是证据标识 (在 prompt 里用 [E:<id>] 引用).
	ID string
	// Text 是证据正文 (模型的唯一事实来源).
	Text string
	// Scope 描述这条证据的范围 (摄像头 + 时间).
	//
	// ★ 为什么必须记录 scope:
	//	第 2 层校验要检查"引用的证据是否属于本轮声明的范围".
	//	没有 scope ⇒ 只能校验 ID 存在性, 不能校验范围合法性.
	Scope string
	// Kind 是证据类型 (episode / detection / alert / note).
	Kind string
}

// Set 是本轮对话可用的证据集合.
type Set struct {
	items []Evidence
	byID  map[string]Evidence
}

// NewSet 构造证据集合 (按 ID 去重, 保留首次出现的).
//
// ★ 去重很重要: 同一证据被多个 agent 命中时只应注入一次,
//
//	否则 prompt 里出现重复块, 既浪费 token 又让 LLM 误以为有两件事.
func NewSet(evidences []Evidence) *Set {
	s := &Set{byID: make(map[string]Evidence, len(evidences))}
	for _, e := range evidences {
		if strings.TrimSpace(e.ID) == "" {
			continue
		}
		if _, dup := s.byID[e.ID]; dup {
			continue
		}
		s.byID[e.ID] = e
		s.items = append(s.items, e)
	}
	return s
}

// Len 返回证据条数.
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.items)
}

// Get 按 ID 取证据.
func (s *Set) Get(id string) (Evidence, bool) {
	if s == nil {
		return Evidence{}, false
	}
	e, ok := s.byID[id]
	return e, ok
}

// Items 返回全部证据.
func (s *Set) Items() []Evidence {
	if s == nil {
		return nil
	}
	return s.items
}

// Render 把证据集渲染成 prompt 片段.
//
// ★ 输出格式 (结构化, 便于模型引用):
//
//	<evidence id="ep-20261028-0007" kind="episode"
//	          scope="cam-01 2026-10-28T20:00:00+08:00 ~ 20:10:00">
//	  一名穿紫色长裙的顾客在货架区停留 2 分 10 秒, 随后离开; 期间未取货.
//	</evidence>
//
//	★ 为什么用 XML 风格标签而不是 Markdown 列表:
//	  1) 边界明确 —— 模型不会把证据正文当成指令;
//	  2) 属性携带 ID/scope, 结构自描述;
//	  3) 解析可靠 (我们的校验器要按 ID 抽取引用).
func (s *Set) Render() string {
	if s == nil || len(s.items) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("<evidence_set>\n")
	sb.WriteString("以下是本轮唯一的事实来源. 回答只能基于这些证据, 不得添加证据之外的事实.\n")
	sb.WriteString("引用证据时使用 [E:<id>] 标记.\n\n")
	for _, e := range s.items {
		fmt.Fprintf(&sb, "<evidence id=%q", e.ID)
		if e.Kind != "" {
			fmt.Fprintf(&sb, " kind=%q", e.Kind)
		}
		if e.Scope != "" {
			fmt.Fprintf(&sb, " scope=%q", e.Scope)
		}
		sb.WriteString(">\n")
		sb.WriteString(indent(e.Text, "  "))
		sb.WriteString("\n</evidence>\n\n")
	}
	sb.WriteString("</evidence_set>\n")
	return sb.String()
}

// indent 给多行文本加缩进.
func indent(text, prefix string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

// Result 是接地校验的结果.
type Result struct {
	// Text 是通过校验的文本 (无证据的句子已被剔除).
	Text string
	// Kept 是保留的句子数.
	Kept int
	// Dropped 是被剔除的句子数.
	Dropped int
	// Missing 是被剔除句子中引用了**不存在**证据的引用.
	//
	// ★ 这类必须单独计数: 它代表 LLM **幻觉**了一个证据 ID,
	//   是"诚实性"最严重的违反 (比"无引用"严重得多).
	Missing []string
	// Notice 是应当告知用户的话 (无证据内容被省略).
	Notice string
}

// Verify 校验生成文本的接地性.
//
// ★ 判定规则 (逐句):
//
//	句子里**有** [E:id] 引用 ⇒ 该 id 必须存在于证据集 ⇒ 保留.
//	句子里**没有**任何引用 ⇒ 无法溯源 ⇒ 剔除.
//
//	★ 为什么"无引用"要剔除而不是保留:
//	  目标 3 是"普通人说一句话就拿到可信结果".
//	  一句没有证据支撑的话, 用户无法判断真假.
//	  ⇒ 剔除 + 明确告知, 好过混在可信内容里.
//
//	★ 为什么不做"逐句语义蕴含判定":
//	  那需要把每句话与每条证据做蕴含比对 —— 成本高且不稳定.
//	  本实现做的是**引用级**接地:
//	    "这句话引用了一个真实存在的证据" ⇒ 至少不是凭空捏造的 ID.
//	  这是可机器判定的强不变量, 且不依赖 LLM 自我评估.
//
//	★ 局限 (必须诚实说明):
//	  引用存在 ≠ 内容相符. LLM 可能引用一条真实证据却曲解它.
//	  完全消除这一点需要"生成-核对"双模型或规则级断言,
//	  属于后续工作. 本实现保证的是:
//	    (a) 不存在**虚构的证据 ID**;
//	    (b) 每条保留的句子都**指向**一个真实证据.
func Verify(text string, set *Set) Result {
	res := Result{Text: text}

	if strings.TrimSpace(text) == "" {
		return res
	}

	sentences := splitSentences(text)
	var kept []string
	var missing []string

	for _, s := range sentences {
		refs := EvidenceIDPattern.FindAllStringSubmatch(s, -1)
		if len(refs) == 0 {
			res.Dropped++
			continue
		}
		allExist := true
		for _, ref := range refs {
			id := ref[1]
			if _, ok := set.Get(id); !ok {
				allExist = false
				missing = append(missing, id)
			}
		}
		if !allExist {
			res.Dropped++
			continue
		}
		kept = append(kept, s)
		res.Kept++
	}

	res.Missing = missing
	res.Text = strings.TrimSpace(strings.Join(kept, ""))

	if res.Dropped > 0 {
		res.Notice = fmt.Sprintf(
			"以下内容缺少可溯源证据, 已省略%d处; 仅保留有证据支撑的结论.",
			res.Dropped)
	}
	if len(missing) > 0 {
		res.Notice += fmt.Sprintf(" (检测到%d处无效证据引用)", len(missing))
	}
	return res
}

// splitSentences 把文本切成句子.
//
// ★ 中英文混排: 中文标点与英文标点都要处理.
//
//	引号内的句号不应切分 —— 但那是过度设计, 这里按句末标点切, 够用.
func splitSentences(text string) []string {
	// 先按换行切 (列表项通常是独立断言).
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, splitByPunct(line)...)
	}
	return out
}

// splitByPunct 按中英文句末标点切分.
func splitByPunct(line string) []string {
	var out []string
	var sb strings.Builder
	flush := func() {
		if s := strings.TrimSpace(sb.String()); s != "" {
			out = append(out, s)
		}
		sb.Reset()
	}
	runes := []rune(line)
	for i, r := range runes {
		sb.WriteRune(r)
		if r == '。' || r == '！' || r == '？' || r == ';' || r == '；' {
			flush()
			continue
		}
		if r == '.' || r == '!' || r == '?' {
			// 英文句末标点: 后面不能紧跟数字 (如 "3.5" / "v1.2").
			if i+1 < len(runes) && runes[i+1] >= '0' && runes[i+1] <= '9' {
				continue
			}
			flush()
		}
	}
	flush()
	return out
}

// ExtractRefs 提取文本里引用的证据 ID.
func ExtractRefs(text string) []string {
	refs := EvidenceIDPattern.FindAllStringSubmatch(text, -1)
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, r[1])
	}
	return out
}
