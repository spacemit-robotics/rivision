/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    fanout.go
 * @Brief     :    Provides parallel fan-out search with per-worker and total timeouts.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package search

import (
	"context"
	"sync"
	"time"

	"github.com/rivision/rivision_hub/hub_app/pkg/worker"
)

// Fanout dispatches a search request to multiple workers in parallel with
// per-worker and total timeouts.
type Fanout struct {
	perWorkerTimeout time.Duration
	totalTimeout     time.Duration
}

// NewFanout creates a new Fanout dispatcher.
//
// Defaults: perWorker=3s, total=6s. Zero values are replaced with the defaults.
func NewFanout(perWorker, total time.Duration) *Fanout {
	if perWorker == 0 {
		perWorker = 3 * time.Second
	}
	if total == 0 {
		total = 6 * time.Second
	}
	return &Fanout{perWorkerTimeout: perWorker, totalTimeout: total}
}

// FanoutResult aggregates the responses from all workers.
type FanoutResult struct {
	Responses        []*WorkerSearchResponse
	Failed          []string // 失败的 worker IDs
	// ★ P0 FIX (2026-09-02): negation_query / aggregate_query 结果收集
	NegationResults  []NegationResult
	AggregateResults []AggregateResult
	// ★ 新增 (2026-10-26): DataSource 汇总各 worker 返回的 source 字段.
	//
	//	"alerts" / "detections" / "" (未知/混合).
	//	多 worker 时: 全部为 alerts 才算 "alerts"; 否则留空表示混合
	//	(混合场景下 total_events 不宜声称是纯事件数).
	DataSource string
}

// Fanout dispatches the request to every worker in parallel and aggregates
// the results.
//
// Failure isolation: a single worker failure does not abort the whole call,
// the failed worker ID is recorded in Failed. After the total timeout fires,
// any outstanding calls are treated as failures.
func (f *Fanout) Fanout(ctx context.Context, workers []*worker.Worker,
	req *FederatedSearchRequest) *FanoutResult {

	ctx, cancel := context.WithTimeout(ctx, f.totalTimeout)
	defer cancel()

	result := &FanoutResult{
		Responses:        make([]*WorkerSearchResponse, 0, len(workers)),
		Failed:          make([]string, 0),
		NegationResults:  make([]NegationResult, 0),
		AggregateResults: make([]AggregateResult, 0),
	}

	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, w := range workers {
		wg.Add(1)
		go func(w *worker.Worker) {
			defer wg.Done()

			// 单 worker 单独 ctx (per-worker timeout)
			workerCtx, workerCancel := context.WithTimeout(ctx, f.perWorkerTimeout)
			defer workerCancel()

			client := NewWorkerSearchClient(w)
			resp, err := client.Search(workerCtx, req)

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				result.Failed = append(result.Failed, w.ID)
				LogError(w.ID, err)
				return
			}
			resp.NodeID = w.ID // 确保 node_id 被设置
			result.Responses = append(result.Responses, resp)

			// ★ P0 FIX (2026-09-02): 收集 negation / aggregate 结果
			if len(resp.NegationResults) > 0 {
				result.NegationResults = append(result.NegationResults, resp.NegationResults...)
			}
			if len(resp.AggregateResults) > 0 {
				result.AggregateResults = append(result.AggregateResults, resp.AggregateResults...)
			}
			// ★ 新增 (2026-10-26): 汇总数据来源.
			// 只有所有成功响应都是同一 source 时才标记; 出现混合则留空
			// (混合场景下 len(Results) 既不是纯事件数也不是纯检出数).
			if resp.Source != "" {
				if result.DataSource == "" {
					result.DataSource = resp.Source
				} else if result.DataSource != resp.Source {
					result.DataSource = "" // 混合 → 不声称口径
				}
			}
		}(w)
	}

	wg.Wait()
	return result
}
