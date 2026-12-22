/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    manager.go
 * @Package   :    vector
 * @Brief     :    向量存储管理器，对接 Qdrant 实现 CLIP embedding 存储和检索
 * @Component :    Vector Storage
 * @Backend   :    Qdrant (http://localhost:6333)
 *
 *------------------------------------------------------------------------------
 */
package vector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/rivision/rivision_worker/worker_app/pkg/config"
)

// Manager Qdrant 向量管理器 (REST API 版本)
type Manager struct {
	cfg    *config.VectorConfig
	client *http.Client
}

// NewManager 创建向量管理器
func NewManager(cfg *config.VectorConfig) (*Manager, error) {
	return &Manager{
		cfg: cfg,
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
	}, nil
}

// UpsertPoint 插入或更新向量
func (m *Manager) UpsertPoint(ctx context.Context, collection string, point *Point) error {
	payload := map[string]interface{}{
		"points": []map[string]interface{}{
			{
				"id":      point.ID,
				"vector":  point.Vector,
				"payload": point.Payload,
			},
		},
	}

	url := fmt.Sprintf("%s/collections/%s/points", m.cfg.Addr, collection)
	return m.doRequest(ctx, "PUT", url, payload, nil)
}

// Search 搜索最近邻
func (m *Manager) Search(ctx context.Context, collection string, vector []float32, limit int) ([]SearchResult, error) {
	return m.searchInternal(ctx, collection, vector, limit, nil)
}

// SearchWithFilter 搜索最近邻并附加 filter (P0 FIX 2026-09-02)
//
// filter 为 nil 时退化为 Search.
func (m *Manager) SearchWithFilter(ctx context.Context, collection string, vector []float32, filter *Filter, limit int) ([]SearchResult, error) {
	if filter == nil {
		return m.Search(ctx, collection, vector, limit)
	}
	return m.searchInternal(ctx, collection, vector, limit, filter)
}

// searchInternal 内部搜索实现 (支持可选 filter)
func (m *Manager) searchInternal(ctx context.Context, collection string, vector []float32, limit int, filter *Filter) ([]SearchResult, error) {
	payload := map[string]interface{}{
		"vector":       vector,
		"limit":        limit,
		"with_payload": true, // 请求返回 payload
	}
	if filter != nil {
		payload["filter"] = filterToQdrant(filter)
	}

	url := fmt.Sprintf("%s/collections/%s/points/search", m.cfg.Addr, collection)

	var resp struct {
		Result []SearchResult `json:"result"`
	}
	if err := m.doRequest(ctx, "POST", url, payload, &resp); err != nil {
		return nil, err
	}

	return resp.Result, nil
}

// Delete 删除向量
func (m *Manager) Delete(ctx context.Context, collection string, id uint64) error {
	payload := map[string]interface{}{
		"points": []uint64{id},
	}

	url := fmt.Sprintf("%s/collections/%s/points/delete", m.cfg.Addr, collection)
	return m.doRequest(ctx, "POST", url, payload, nil)
}

// DefaultDim 默认向量维度 (CLIP cn-clip-k3 输出)
const DefaultDim = 512

// DefaultDistance 默认距离度量
const DefaultDistance = "Cosine"

// EnsureCollection 确保 collection 存在且向量配置正确 (idempotent)。
//   - 先 GET /collections/{name}, 200 表示存在.
//   - 404 才 PUT 创建.
//   - 200 返回时验证向量配置是否正确 (size/distance), 不正确则重建.
func (m *Manager) EnsureCollection(ctx context.Context, collection string, vectorSize int) error {
	if collection == "" {
		return fmt.Errorf("collection name is empty")
	}
	if vectorSize <= 0 {
		return fmt.Errorf("vector size must be > 0, got %d", vectorSize)
	}

	getURL := fmt.Sprintf("%s/collections/%s", m.cfg.Addr, collection)
	req, err := http.NewRequestWithContext(ctx, "GET", getURL, nil)
	if err != nil {
		return fmt.Errorf("create GET request: %w", err)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("GET collection: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case 200:
		// 验证现有 collection 的向量配置是否正确
		var info struct {
			Result struct {
				Config struct {
					Params struct {
						// Qdrant 可能返回:
						// 1. 默认向量: "vectors": {"size": 512, "distance": "Cosine"}
						// 2. Named vectors: "vectors": {"default": {"size": 512, "distance": "Cosine"}}
						Vectors json.RawMessage `json:"vectors"`
					} `json:"params"`
				} `json:"config"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
			return fmt.Errorf("decode collection info: %w", err)
		}

		// 先尝试解析为 named vectors (map)
		var namedVectors map[string]struct {
			Size     int    `json:"size"`
			Distance string `json:"distance"`
		}
		valid := false
		if err := json.Unmarshal(info.Result.Config.Params.Vectors, &namedVectors); err == nil {
			for _, vcfg := range namedVectors {
				if vcfg.Size == vectorSize && vcfg.Distance == DefaultDistance {
					valid = true
					break
				}
			}
		} else {
			// 尝试解析为默认向量对象 (非 map)
			var defaultVector struct {
				Size     int    `json:"size"`
				Distance string `json:"distance"`
			}
			if err := json.Unmarshal(info.Result.Config.Params.Vectors, &defaultVector); err == nil {
				if defaultVector.Size == vectorSize && defaultVector.Distance == DefaultDistance {
					valid = true
				}
			}
		}

		// vectors: {} (空配置) 或维度不匹配 → 需要重建
		if !valid {
			m.client.Timeout = 60 * time.Second // 重建 collection 可能需要更长时间
			if err := m.deleteCollection(ctx, collection); err != nil {
				return fmt.Errorf("recreate collection failed: delete old collection: %w", err)
			}
			if err := m.CreateCollection(ctx, collection, vectorSize); err != nil {
				return fmt.Errorf("recreate collection failed: create new: %w", err)
			}
			return nil
		}
		return nil

	case 404:
		// 不存在, 走创建路径
		return m.CreateCollection(ctx, collection, vectorSize)

	default:
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("unexpected GET status %d: %s", resp.StatusCode, string(body))
	}
}

// deleteCollection 删除 collection
func (m *Manager) deleteCollection(ctx context.Context, collection string) error {
	delURL := fmt.Sprintf("%s/collections/%s", m.cfg.Addr, collection)
	req, err := http.NewRequestWithContext(ctx, "DELETE", delURL, nil)
	if err != nil {
		return fmt.Errorf("create DELETE request: %w", err)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("DELETE collection: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 && resp.StatusCode != 404 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("DELETE status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// CreateCollection 创建 Collection
func (m *Manager) CreateCollection(ctx context.Context, collection string, vectorSize int) error {
	// Qdrant 1.x API: 直接在根级别传递向量配置，不需要 "create" 包装
	payload := map[string]interface{}{
		"vectors": map[string]interface{}{
			"size":     vectorSize,
			"distance": DefaultDistance,
		},
	}

	url := fmt.Sprintf("%s/collections/%s", m.cfg.Addr, collection)
	return m.doRequest(ctx, "PUT", url, payload, nil)
}

// doRequest 发送 HTTP 请求
func (m *Manager) doRequest(ctx context.Context, method, url string, payload, result interface{}) error {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		body = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	// 检查 HTTP 状态码
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	if result != nil {
		// 空响应体时 Decode 会失败，视为成功
		if err := json.NewDecoder(resp.Body).Decode(result); err != nil && err != io.EOF {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

// Close 关闭客户端
func (m *Manager) Close() error {
	return nil
}

// Point 向量点
type Point struct {
	ID     uint64
	Vector []float32
	// Payload 负载数据
	Payload map[string]interface{}
}

// SearchResult 搜索结果
type SearchResult struct {
	ID     uint64    `json:"id"`
	Score  float64   `json:"score"`
	Vector []float32 `json:"vector,omitempty"`
	// Payload 包含附加信息 (从 Qdrant 返回)
	Payload map[string]interface{} `json:"payload,omitempty"`
}

// Condition Qdrant filter 单个条件 (P0 FIX 2026-09-02)
//
// Op 支持值:
//   - "match_any": Value 必须是 []string, 表示字段 IN (...)
//   - "match":      Value 必须是 string/number/bool, 字段 = Value
//   - "gte":        Value 必须是 number, 字段 >= Value
//   - "lte":        Value 必须是 number, 字段 <= Value
//   - "gt":         Value 必须是 number, 字段 > Value
//   - "lt":         Value 必须是 number, 字段 < Value
type Condition struct {
	Field string      `json:"field"`
	Op    string      `json:"op"`
	Value interface{} `json:"value"`
}

// Filter Qdrant filter 容器 (P0 FIX 2026-09-02)
//
// Must 内的条件必须全部满足 (AND 语义).
// MustNot 内的条件必须全部不满足 (NOT 语义) — 用于排除特定类名/摄像头/时间段.
type Filter struct {
	Must    []Condition `json:"must"`     // 必须满足 (AND)
	MustNot []Condition `json:"must_not"` // 必须不满足 (NOT) — 排除过滤
}

// filterToQdrant 转换为 Qdrant REST API filter 格式
//
// Qdrant filter 格式:
//   {
//     "must": [...],
//     "must_not": [{ "key": "class_name", "match": { "value": "person" } }]
//   }
func filterToQdrant(f *Filter) map[string]interface{} {
	if f == nil || (len(f.Must) == 0 && len(f.MustNot) == 0) {
		return nil
	}
	result := make(map[string]interface{})
	if len(f.Must) > 0 {
		must := make([]map[string]interface{}, 0, len(f.Must))
		for _, c := range f.Must {
			must = append(must, conditionToQdrant(c))
		}
		result["must"] = must
	}
	if len(f.MustNot) > 0 {
		mustNot := make([]map[string]interface{}, 0, len(f.MustNot))
		for _, c := range f.MustNot {
			mustNot = append(mustNot, conditionToQdrant(c))
		}
		result["must_not"] = mustNot
	}
	return result
}

// conditionToQdrant 将单个 Condition 转换为 Qdrant 格式
func conditionToQdrant(c Condition) map[string]interface{} {
	entry := map[string]interface{}{"key": c.Field}
	switch c.Op {
	case "match_any":
		entry["match"] = map[string]interface{}{"any": c.Value}
	case "match":
		entry["match"] = map[string]interface{}{"value": c.Value}
	case "gte":
		entry["range"] = map[string]interface{}{"gte": c.Value}
	case "lte":
		entry["range"] = map[string]interface{}{"lte": c.Value}
	case "gt":
		entry["range"] = map[string]interface{}{"gt": c.Value}
	case "lt":
		entry["range"] = map[string]interface{}{"lt": c.Value}
	default:
		entry["match"] = map[string]interface{}{"value": c.Value}
	}
	return entry
}
