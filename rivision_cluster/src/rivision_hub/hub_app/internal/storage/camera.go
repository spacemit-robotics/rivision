/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    camera.go
 * @Brief     :    Camera, camera group and AI config storage access object.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Camera represents a camera in the database
type Camera struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	URL      string `json:"url"`
	Protocol string `json:"protocol"`
	NodeID   string `json:"node_id"`
	GroupID  string `json:"group_id"`
	// Location 是**自由文本**位置标签 ("东门"/"3 号车间").
	//
	// ★ 2026-11-04: 它已**不再是空间的权威载体** (那是 CameraZoneID 的职责),
	//   但因为被大量消费方使用 (IntentParser / reranker / LLM prompt / 前端),
	//   保留为兼容字段 —— 同时作为 zone 的**显示别名**.
	Location string `json:"location"`
	// CameraZoneID 是该摄像头所属**区域**的 ID (指向 zones 表).
	//
	// ★ 为什么需要它 (bug #episode-zone-always-empty):
	//   ① 层级: zones.parent_id 让"园区→厂房→车间"可表达,
	//      而 location 是扁平字符串, 表达不了.
	//   ② 引用完整性: 用 ID 而非名字 ⇒ 区域改名不破坏历史引用.
	//   ③ 时点快照: 摄像头换区域后, 历史 Episode 仍记着**当时**的区域.
	CameraZoneID   string `json:"camera_zone_id,omitempty"`
	Description    string `json:"description"`
	Enabled        bool   `json:"enabled"`
	Status         string `json:"status"`
	Config         string `json:"config"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
}

// CameraGroup represents a camera group
type CameraGroup struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// CameraConfig holds AI configuration and ONVIF device credentials.
type CameraConfig struct {
	AIConfigs     []AIConfigItem `json:"ai_configs"`
	ONVIFUsername string         `json:"onvif_username,omitempty"`
	ONVIFPassword string         `json:"onvif_password,omitempty"`
	ONVIFHost     string         `json:"onvif_host,omitempty"`
	ONVIFPort     int            `json:"onvif_port,omitempty"`
	// P1-7 FIX: SampleFPS 参与 ConfigDigest 计算, 0 表示未设置.
	SampleFPS int `json:"sample_fps,omitempty"`
}

// Clone 返回配置的深拷贝.
//
// ★ 2026-11-03 新增 (bug #config-drift-detection-never-fires).
//
//	为什么需要它:
//	  调用方常常需要同时持有"修改前的快照"和"修改后的配置",
//	  例如 API 层算 digest 对比时:
//	    prevCfg = 解析旧配置        (快照, 之后绝不能再变)
//	    cfg    = prevCfg 的副本      (在这个副本上改)
//	  若直接 `cfg := prevCfg` (指针别名), 改 cfg 就是改 prevCfg
//	  ⇒ oldDigest 和 newDigest 算的是同一份数据 ⇒ digestChanged 永远 false.
//
//	注意: AIConfigs 是切片, 必须逐元素拷贝 (不能只拷切片头).
func (c *CameraConfig) Clone() *CameraConfig {
	if c == nil {
		return &CameraConfig{}
	}
	out := &CameraConfig{
		ONVIFUsername: c.ONVIFUsername,
		ONVIFPassword: c.ONVIFPassword,
		ONVIFHost:     c.ONVIFHost,
		ONVIFPort:     c.ONVIFPort,
		SampleFPS:     c.SampleFPS,
	}
	if c.AIConfigs != nil {
		out.AIConfigs = make([]AIConfigItem, len(c.AIConfigs))
		copy(out.AIConfigs, c.AIConfigs)
	}
	return out
}

// AIConfigItem represents a single AI model binding on a camera.
type AIConfigItem struct {
	Type         string  `json:"type"`
	ModelID      string  `json:"model_id"`
	Threshold    float64 `json:"threshold"`
	Enabled      bool    `json:"enabled"`
	CoreAffinity string  `json:"core_affinity"`
	CoreCount    int     `json:"core_count"`
}

// CameraDAO handles camera database operations
type CameraDAO struct {
	db *DB
}

// NewCameraDAO creates a new CameraDAO
func NewCameraDAO(db *DB) *CameraDAO {
	return &CameraDAO{db: db}
}

// List returns all cameras with optional filtering
func (d *CameraDAO) List(nodeID string, groupID string, status string, limit, offset int) ([]*Camera, int, error) {
	query := "SELECT id, name, url, protocol, node_id, group_id, location, camera_zone_id, description, enabled, status, config, created_at, updated_at FROM cameras WHERE 1=1"
	countQuery := "SELECT COUNT(*) FROM cameras WHERE 1=1"
	args := []interface{}{}

	if nodeID != "" {
		query += " AND node_id = ?"
		countQuery += " AND node_id = ?"
		args = append(args, nodeID)
	}
	if groupID != "" {
		query += " AND group_id = ?"
		countQuery += " AND group_id = ?"
		args = append(args, groupID)
	}
	if status != "" {
		query += " AND status = ?"
		countQuery += " AND status = ?"
		args = append(args, status)
	}

	var total int
	if err := d.db.QueryRow(countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count cameras: %w", err)
	}

	query += " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("query cameras: %w", err)
	}
	defer rows.Close()

	var cameras []*Camera
	for rows.Next() {
		c := &Camera{}
		if err := rows.Scan(&c.ID, &c.Name, &c.URL, &c.Protocol, &c.NodeID, &c.GroupID, &c.Location, &c.CameraZoneID, &c.Description, &c.Enabled, &c.Status, &c.Config, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scan camera: %w", err)
		}
		cameras = append(cameras, c)
	}

	return cameras, total, nil
}

// Get returns a camera by ID
func (d *CameraDAO) Get(id string) (*Camera, error) {
	c := &Camera{}
	err := d.db.QueryRow(`
		SELECT id, name, url, protocol, node_id, group_id, location, camera_zone_id, description,
		       enabled, status, config, created_at, updated_at
 		FROM cameras WHERE id = ?`, id).Scan(
		&c.ID, &c.Name, &c.URL, &c.Protocol, &c.NodeID, &c.GroupID, &c.Location, &c.CameraZoneID, &c.Description,
		&c.Enabled, &c.Status, &c.Config, &c.CreatedAt, &c.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get camera: %w", err)
	}
	return c, nil
}

// GetByURL returns the camera that uses the given RTSP URL.
// 用于 RTSP URL 唯一性去重（P0 FIX: 同 URL 重复创建应复用现有记录）。
// 不带 enabled 过滤：URL 是身份的物理标识，禁用状态下也应复用（同 URL 全局唯一）。
// 若 cam 处于 disabled 状态，Create 处理会把它重新激活（用复用现有 ID 的方式）。
func (d *CameraDAO) GetByURL(url string) (*Camera, error) {
	if url == "" {
		return nil, nil
	}
	c := &Camera{}
	err := d.db.QueryRow(`
		SELECT id, name, url, protocol, node_id, group_id, location, camera_zone_id, description,
		       enabled, status, config, created_at, updated_at
		FROM cameras WHERE url = ?
		ORDER BY created_at ASC LIMIT 1`, url).Scan(
		&c.ID, &c.Name, &c.URL, &c.Protocol, &c.NodeID, &c.GroupID, &c.Location, &c.CameraZoneID, &c.Description,
		&c.Enabled, &c.Status, &c.Config, &c.CreatedAt, &c.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get camera by url: %w", err)
	}
	return c, nil
}

// Create creates a new camera
func (d *CameraDAO) Create(c *Camera) error {
	now := time.Now().Unix()
	c.CreatedAt = now
	c.UpdatedAt = now
	if c.Protocol == "" {
		c.Protocol = "rtsp"
	}
	if c.Status == "" {
		c.Status = "offline"
	}

	_, err := d.db.Exec(`
		INSERT INTO cameras (id, name, url, protocol, node_id, group_id, location, camera_zone_id, description, enabled, status, config, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, c.URL, c.Protocol, c.NodeID, c.GroupID, c.Location, c.CameraZoneID, c.Description,
		c.Enabled, c.Status, c.Config, c.CreatedAt, c.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create camera: %w", err)
	}
	return nil
}

// Update updates an existing camera
func (d *CameraDAO) Update(c *Camera) error {
	c.UpdatedAt = time.Now().Unix()
	_, err := d.db.Exec(`
		UPDATE cameras SET name=?, url=?, protocol=?, node_id=?, group_id=?, location=?, camera_zone_id=?, description=?, enabled=?, status=?, config=?, updated_at=?
		WHERE id=?`,
		c.Name, c.URL, c.Protocol, c.NodeID, c.GroupID, c.Location, c.CameraZoneID, c.Description,
		c.Enabled, c.Status, c.Config, c.UpdatedAt, c.ID)
	if err != nil {
		return fmt.Errorf("update camera: %w", err)
	}
	return nil
}

// Delete deletes a camera by ID
func (d *CameraDAO) Delete(id string) error {
	_, err := d.db.Exec("DELETE FROM cameras WHERE id=?", id)
	if err != nil {
		return fmt.Errorf("delete camera: %w", err)
	}
	return nil
}

// UpdateStatus updates camera status
func (d *CameraDAO) UpdateStatus(id, status string) error {
	_, err := d.db.Exec("UPDATE cameras SET status=?, updated_at=? WHERE id=?", status, time.Now().Unix(), id)
	return err
}

// AssignToNode assigns a camera to a worker node
func (d *CameraDAO) AssignToNode(cameraID, nodeID string) error {
	_, err := d.db.Exec("UPDATE cameras SET node_id=?, updated_at=? WHERE id=?", nodeID, time.Now().Unix(), cameraID)
	return err
}

// ListGroups returns all camera groups
func (d *CameraDAO) ListGroups() ([]*CameraGroup, error) {
	rows, err := d.db.Query("SELECT id, name, description, created_at, updated_at FROM camera_groups ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("list groups: %w", err)
	}
	defer rows.Close()

	var groups []*CameraGroup
	for rows.Next() {
		g := &CameraGroup{}
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &g.CreatedAt, &g.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan group: %w", err)
		}
		groups = append(groups, g)
	}
	return groups, nil
}

// ListByLocation returns camera IDs by location field (模糊匹配)
//
// P0 FIX (2026-09-08, bug #location-to-camera-ids-精确匹配失败):
//
//	修复前: 使用精确匹配 "WHERE location = ?", 导致 "东门" 无法匹配 "东门A" / "东门CAM-01"
//	修复: 改用 "WHERE location LIKE '%keyword%'" 进行模糊匹配.
//
// 用法:
//
//	location = "东门"     → WHERE location LIKE '%东门%'   → 匹配 "东门A", "东门CAM-01", "东门附近"
//	location = "东门CAM-01" → WHERE location LIKE '%东门CAM-01%' → 精确匹配 "东门CAM-01"
//	location = "东门A"     → WHERE location LIKE '%东门A%'   → 匹配 "东门A"
func (d *CameraDAO) ListByLocation(location string) ([]string, error) {
	// 模糊匹配: 包含该关键词的所有摄像头
	pattern := "%" + location + "%"
	rows, err := d.db.Query("SELECT id FROM cameras WHERE location LIKE ? AND enabled = 1", pattern)
	if err != nil {
		return nil, fmt.Errorf("list by location: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// ListDistinctLocations returns all unique non-empty locations
func (d *CameraDAO) ListDistinctLocations() ([]string, error) {
	rows, err := d.db.Query("SELECT DISTINCT location FROM cameras WHERE location IS NOT NULL AND location != '' AND enabled = 1 ORDER BY location")
	if err != nil {
		return nil, fmt.Errorf("list distinct locations: %w", err)
	}
	defer rows.Close()

	var locations []string
	for rows.Next() {
		var loc string
		if err := rows.Scan(&loc); err != nil {
			continue
		}
		locations = append(locations, loc)
	}
	return locations, nil
}

// ListByLocationExact returns camera IDs whose location EXACTLY equals the given value.
//
// ★ 方案 B (2026-10-21): 与 ListByLocation (LIKE 模糊) 的区别.
//
//	ListByLocation 适用于 **自然语言意图解析** ("东门" 应命中 "东门A"/"东门CAM-01"),
//	属于"尽力而为"的猜测.
//
//	本方法适用于 **用户显式选择** (前端 location chip 选中了 "前区" 就只该是 "前区"),
//	必须精确匹配, 否则:
//	  选 "前区" → LIKE '%前区%' 会误命中 "前区收银台" / "前区A" 等其他位置,
//	  造成"用户选了 1 个位置, 结果查询了 3 个位置"的数据越权.
//
// 查不到时返回空切片 (不是 error): 调用方 (router) 跳过该位置即可.
func (d *CameraDAO) ListByLocationExact(location string) ([]string, error) {
	location = strings.TrimSpace(location)
	if location == "" {
		return nil, nil
	}
	rows, err := d.db.Query("SELECT id FROM cameras WHERE location = ? AND enabled = 1", location)
	if err != nil {
		return nil, fmt.Errorf("list by location exact: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// ListByCameraZoneIDs returns camera IDs belonging to any of the given zone IDs.
//
// ★ 为什么需要 (bug #episode-zone-always-empty 的上游解法):
//
//	有了 zones 层级后, "查某区域下的摄像头"应该走 **zone_id** 而不是
//	自由文本 location 的 LIKE 匹配.
//
//	★ 为什么这是**结构性**改进 (而非又一种匹配方式):
//	  location LIKE '%东门%' 的问题:
//	    ① 无法区分"东门" 和 "东门A区" 是父子还是并列
//	       (实测线上 zone 值就有 "东门"(589) 与 "东门A区"(1668) 两种)
//	    ② 误命中: "小门岗" LIKE '%门%' 会命中
//	    ③ 无法表达层级包含: 用户问 "1 号厂房" 时,
//	       厂房下的 "东门"/"西门"/"3 号车间" 都要召回
//	       ⇒ 用 zone_id + zones.parent_id 递归展开即可精确实现.
//
//	★ 为什么允许 zoneIDs 为空:
//	  调用方可能没有 zone 上下文 ⇒ 返回空 (不报错).
func (d *CameraDAO) ListByCameraZoneIDs(zoneIDs []string) ([]string, error) {
	ids := make([]any, 0, len(zoneIDs))
	ph := make([]string, 0, len(zoneIDs))
	for _, z := range zoneIDs {
		z = strings.TrimSpace(z)
		if z == "" {
			continue
		}
		ph = append(ph, "?")
		ids = append(ids, z)
	}
	if len(ph) == 0 {
		return nil, nil
	}
	rows, err := d.db.Query(
		"SELECT id FROM cameras WHERE camera_zone_id IN ("+strings.Join(ph, ",")+") AND enabled = 1",
		ids...)
	if err != nil {
		return nil, fmt.Errorf("list by camera zone ids: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListAll returns all cameras with ID and Name only
func (d *CameraDAO) ListAll() ([]struct{ ID, Name string }, error) {
	rows, err := d.db.Query("SELECT id, name FROM cameras WHERE enabled = 1")
	if err != nil {
		return nil, fmt.Errorf("list all cameras: %w", err)
	}
	defer rows.Close()

	var result []struct{ ID, Name string }
	for rows.Next() {
		var item struct{ ID, Name string }
		if err := rows.Scan(&item.ID, &item.Name); err != nil {
			continue
		}
		result = append(result, item)
	}
	return result, nil
}

// CreateGroup creates a new camera group
func (d *CameraDAO) CreateGroup(g *CameraGroup) error {
	now := time.Now().Unix()
	g.CreatedAt = now
	g.UpdatedAt = now
	_, err := d.db.Exec(`
		INSERT INTO camera_groups (id, name, description, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`,
		g.ID, g.Name, g.Description, g.CreatedAt, g.UpdatedAt)
	return err
}

// ParseCameraConfig parses camera config JSON
func ParseCameraConfig(configJSON string) (*CameraConfig, error) {
	if configJSON == "" {
		return &CameraConfig{}, nil
	}
	var cfg CameraConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// MarshalCameraConfig marshals camera config to JSON
func MarshalCameraConfig(cfg *CameraConfig) string {
	data, _ := json.Marshal(cfg)
	return string(data)
}
