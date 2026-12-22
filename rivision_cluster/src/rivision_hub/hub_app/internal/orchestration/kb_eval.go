/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    kb_eval.go
 * @Brief     :    Phase3 kb eval —— GoalCompiler 离线回归基准 (契约 §8 联调第一课).
 * @History   :
 *    2026-10-28 Initial: Phase 3
 *------------------------------------------------------------------------------
 */

package orchestration

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// EvalCase 是一条评测语料.
type EvalCase struct {
	// ID 用例编号 (如 "kb-001").
	ID string `json:"id"`
	// RawText 用户原话.
	RawText string `json:"raw_text"`
	// ExpectRecipe 期望命中的 recipe id ("" ⇒ 期望 no_match).
	ExpectRecipe string `json:"expect_recipe"`
	// ExpectStatus 期望 status ("" ⇒ 不断言, 只统计).
	ExpectStatus GoalStatus `json:"expect_status"`
	// CameraIDs 上下文 (缺省给默认摄像头, 测 needs_input 时留空).
	CameraIDs []string `json:"camera_ids"`
	// WantSOP 期望 sop_preview 非空 (默认 true, no_match 用例除外).
	WantSOP bool `json:"want_sop"`
}

// EvalResult 是单条评测结果.
type EvalResult struct {
	CaseID      string     `json:"case_id"`
	Pass        bool       `json:"pass"`
	GotRecipe   string     `json:"got_recipe"`
	GotStatus   GoalStatus `json:"got_status"`
	Confidence  float64    `json:"confidence"`
	SOPNonEmpty bool       `json:"sop_non_empty"`
	FailReason  string     `json:"fail_reason"`
	DurationMs  int64      `json:"duration_ms"`
}

// EvalReport 是整批评测报告.
type EvalReport struct {
	Total      int            `json:"total"`
	Passed     int            `json:"passed"`
	PassRate   float64        `json:"pass_rate"`
	ByStatus   map[string]int `json:"by_status"`
	Results    []EvalResult   `json:"results"`
	DurationMs int64          `json:"duration_ms"`
}

// DefaultEvalCorpus 是内置回归语料 (零售场景, 随 recipe 种子演进).
//
// ★ 维护约定: 每新增一个 published recipe, 至少加 2 条语料
// (1 条 ready 正例 + 1 条 needs_input/ambiguous 边界).
func DefaultEvalCorpus() []EvalCase {
	withCam := []string{"cam-01"}
	return []EvalCase{
		{ID: "kb-001", RawText: "刚才进店的人后来买了吗, 给我一套话术",
			ExpectRecipe: "r-visit", ExpectStatus: GoalReady, CameraIDs: withCam, WantSOP: true},
		{ID: "kb-002", RawText: "进店顾客跟进一下",
			ExpectRecipe: "r-visit", ExpectStatus: GoalNeedsInput, WantSOP: true},
		{ID: "kb-003", RawText: "帮我复盘一下流失的顾客",
			ExpectRecipe: "r-churn", ExpectStatus: GoalReady, CameraIDs: withCam},
		{ID: "kb-004", RawText: "今天天气怎么样",
			ExpectRecipe: "", ExpectStatus: GoalNoMatch},
		{ID: "kb-005", RawText: "顾客进店又流失了, 帮我看看",
			ExpectRecipe: "", ExpectStatus: "", CameraIDs: withCam}, // 只统计, 不断言 (ambiguous 阈值可调)
	}
}

// RunKBEval 跑整批语料, 返回报告.
//
// pass 判定: ExpectRecipe 非空 ⇒ got 必须相等; ExpectStatus 非空 ⇒ status 必须相等;
// WantSOP ⇒ sop_preview.summary 非空. 三者全过才算 pass.
func RunKBEval(ctx context.Context, gc *GoalCompiler, corpus []EvalCase) (*EvalReport, error) {
	if gc == nil {
		return nil, fmt.Errorf("orchestration: nil compiler")
	}
	if len(corpus) == 0 {
		corpus = DefaultEvalCorpus()
	}
	start := time.Now()
	rep := &EvalReport{ByStatus: map[string]int{}, Results: []EvalResult{}}
	for _, c := range corpus {
		t0 := time.Now()
		res, err := gc.Compile(ctx, &CompileRequest{
			RawText: c.RawText, UserID: "kb-eval", CameraIDs: c.CameraIDs,
			Source: GoalEval,
		})
		er := EvalResult{CaseID: c.ID, DurationMs: time.Since(t0).Milliseconds()}
		if err != nil {
			er.FailReason = "compile error: " + err.Error()
			rep.Results = append(rep.Results, er)
			continue
		}
		er.GotStatus = res.Status
		er.Confidence = res.Confidence
		if res.Recipe != nil {
			er.GotRecipe = res.Recipe.ID
		}
		er.SOPNonEmpty = res.SOPPreview != nil &&
			strings.TrimSpace(res.SOPPreview.Summary) != ""
		rep.ByStatus[string(res.Status)]++

		var fails []string
		if c.ExpectRecipe != "" && er.GotRecipe != c.ExpectRecipe {
			fails = append(fails, fmt.Sprintf("recipe: want %s got %s", c.ExpectRecipe, er.GotRecipe))
		}
		if c.ExpectStatus != "" && er.GotStatus != c.ExpectStatus {
			fails = append(fails, fmt.Sprintf("status: want %s got %s", c.ExpectStatus, er.GotStatus))
		}
		if c.WantSOP && !er.SOPNonEmpty {
			fails = append(fails, "sop_preview empty")
		}
		if len(fails) == 0 {
			er.Pass = true
			rep.Passed++
		} else {
			er.FailReason = strings.Join(fails, "; ")
		}
		rep.Results = append(rep.Results, er)
	}
	rep.Total = len(corpus)
	if rep.Total > 0 {
		rep.PassRate = float64(rep.Passed) / float64(rep.Total)
	}
	rep.DurationMs = time.Since(start).Milliseconds()
	return rep, nil
}
