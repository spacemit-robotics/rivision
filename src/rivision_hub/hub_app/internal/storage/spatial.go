/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    spatial.go
 * @Package   :    storage
 * @Brief     :    空间层级实体 (Site → Zone → Camera) 的存储访问对象.
 *
 * @Architecture:
 *   Site (站点/园区) 1 ── N Zone (区域/楼层/门区) 1 ── N Camera (摄像头)
 *
 * @Brief:
 *   ★ 为什么需要这个层级 (2026-11-04, bug #episode-zone-always-empty):
 *
 *     原设计文档 (docs/knowledge-graph-design.md) 定义了 Site → Zone → Camera,
 *     但**从未实现** ⇒ 系统里唯一的空间语义载体是 cameras.location 这个
 *     **自由文本**字段 ("东门"/"东门A区").
 *
 *     自由文本带来的**四个结构性缺陷**:
 *       ① 无粒度层级: 说不清 "东门" 与 "东门A区" 是同一层还是父子层.
 *          ⇒ 实测线上出现两个值 ("东门" 589 条 / "东门A区" 1668 条),
 *            用户问 "东门" 时只能靠 LIKE 子串碰运气.
 *       ② 无归属: 无法表达 "3 号车间属于 2 号厂房" ⇒ 问 "2 号厂房发生过什么"
 *          必须枚举该厂房下所有区域, 且枚举不完整就会漏.
 *       ③ 无别名位: "门口"/"东门口" 只能硬编码在 Go 代码里
 *          (search/location_alias.go), 运维改不了.
 *       ④ 无时点快照: cameras.location 是**当前值**, 历史 Episode 无法还原
 *          "事件发生时这个摄像头叫什么/在哪儿".
 *
 *     ⇒ 本包把空间语义变成**一等实体**, 让上述四件事都有落点.
 *
 * @Design:
 *   - Zone 是**权威**: cameras.location 降级为"兼容用的自由文本别名".
 *   - 摄像头归属用 zone_id (外键), 不用名字 ⇒ 改名不破坏历史引用.
 *   - Zone 带 parent_zone_id ⇒ 支持任意深度的区域嵌套
 *     ("园区A" → "1 号楼" → "3 层" → "东门").
 *   - zone_aliases 是 JSON 数组 ⇒ 别名可运维, 不必改代码.
 *   - Camera 保留 zone_id 快照列 camera_zone_id ⇒ 历史事件可回溯当时归属.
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

// Site 是一个站点 (园区/工厂/门店).
type Site struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
}

// Zone 是一个区域 (楼层/门区/车间/收银台区).
//
// ★ 为什么 Zone 有 parent_zone_id 而不是靠 site_id 直接挂:
//
//	真实场景的空间层级不止两层:
//	  园区 → 1 号厂房 → 2 号车间 → 东侧通道 → 摄像头
//	只有两层时 site_id 够用, 三层及以上就必须有 parent_zone_id.
//	⇒ 用 parent_zone_id 表达树形, site_id 只表达"归属哪个站点".
type Zone struct {
	ID          string `json:"id"`
	SiteID      string `json:"site_id"`
	ParentID    string `json:"parent_id"`
	Name        string `json:"name"`
	ZoneType    string `json:"zone_type"`
	Description string `json:"description"`
	// Aliases 是该区域的**口语别名** ("门口"/"东门口"), JSON 数组.
	//
	// ★ 为什么别名存数据而不是硬编码:
	//   之前的实现把别名写在 search/location_alias.go 的 Go map 里
	//   ⇒ 运维要加一个别名必须改代码 + 重编译 + 重部署三个组件.
	//   ⇒ 存数据后, 加别名是一次 UPDATE.
	Aliases  []string `json:"aliases"`
	CreatedAt int64   `json:"created_at"`
	UpdatedAt int64   `json:"updated_at"`
}

// SpatialDAO 负责空间层级实体的读写.
type SpatialDAO struct {
	db *DB
}

// NewSpatialDAO 构造 SpatialDAO.
func NewSpatialDAO(db *DB) *SpatialDAO {
	return &SpatialDAO{db: db}
}

// ---------------------------------------------------------------------
// Site
// ---------------------------------------------------------------------

// CreateSite 新建站点.
func (d *SpatialDAO) CreateSite(s *Site) error {
	now := time.Now().Unix()
	s.CreatedAt = now
	s.UpdatedAt = now
	_, err := d.db.Exec(`
		INSERT INTO sites (id, name, description, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`,
		s.ID, s.Name, s.Description, s.CreatedAt, s.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create site %s: %w", s.ID, err)
	}
	return nil
}

// GetSite 按 ID 取站点.
func (d *SpatialDAO) GetSite(id string) (*Site, error) {
	if id == "" {
		return nil, nil
	}
	s := &Site{}
	err := d.db.QueryRow(`
		SELECT id, name, description, created_at, updated_at
		FROM sites WHERE id = ?`, id).Scan(
		&s.ID, &s.Name, &s.Description, &s.CreatedAt, &s.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get site %s: %w", id, err)
	}
	return s, nil
}

// ListSites 列出所有站点.
func (d *SpatialDAO) ListSites() ([]*Site, error) {
	rows, err := d.db.Query(`
		SELECT id, name, description, created_at, updated_at
		FROM sites ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}
	defer rows.Close()

	var out []*Site
	for rows.Next() {
		s := &Site{}
		if err := rows.Scan(&s.ID, &s.Name, &s.Description, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan site: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------
// Zone
// ---------------------------------------------------------------------

// CreateZone 新建区域.
func (d *SpatialDAO) CreateZone(z *Zone) error {
	now := time.Now().Unix()
	z.CreatedAt = now
	z.UpdatedAt = now
	aliases, err := json.Marshal(z.Aliases)
	if err != nil {
		return fmt.Errorf("marshal aliases for zone %s: %w", z.ID, err)
	}
	_, err = d.db.Exec(`
		INSERT INTO zones (id, site_id, parent_id, name, zone_type, description, aliases, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		z.ID, z.SiteID, z.ParentID, z.Name, z.ZoneType, z.Description, string(aliases), z.CreatedAt, z.UpdatedAt)
	if err != nil {
		return fmt.Errorf("create zone %s: %w", z.ID, err)
	}
	return nil
}

// GetZone 按 ID 取区域.
func (d *SpatialDAO) GetZone(id string) (*Zone, error) {
	if id == "" {
		return nil, nil
	}
	z := &Zone{}
	var aliases string
	err := d.db.QueryRow(`
		SELECT id, site_id, parent_id, name, zone_type, description, aliases, created_at, updated_at
		FROM zones WHERE id = ?`, id).Scan(
		&z.ID, &z.SiteID, &z.ParentID, &z.Name, &z.ZoneType, &z.Description,
		&aliases, &z.CreatedAt, &z.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get zone %s: %w", id, err)
	}
	z.Aliases = decodeAliases(aliases)
	return z, nil
}

// ListZones 列出区域.
//
// ★ 为什么支持按 site 过滤:
//
//	前端/Agent 常要"列出某站点下的所有区域"
//	⇒ 避免在应用层再过滤一遍 (SQL 过滤比内存过滤更省).
func (d *SpatialDAO) ListZones(siteID string) ([]*Zone, error) {
	query := `
		SELECT id, site_id, parent_id, name, zone_type, description, aliases, created_at, updated_at
		FROM zones`
	args := []any{}
	if siteID != "" {
		query += ` WHERE site_id = ?`
		args = append(args, siteID)
	}
	query += ` ORDER BY site_id ASC, name ASC`

	rows, err := d.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list zones: %w", err)
	}
	defer rows.Close()

	var out []*Zone
	for rows.Next() {
		z := &Zone{}
		var aliases string
		if err := rows.Scan(&z.ID, &z.SiteID, &z.ParentID, &z.Name, &z.ZoneType,
			&z.Description, &aliases, &z.CreatedAt, &z.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan zone: %w", err)
		}
		z.Aliases = decodeAliases(aliases)
		out = append(out, z)
	}
	return out, rows.Err()
}

// FindZoneByName 按名称查区域 (同一站点内唯一).
//
// ★ 为什么限定 site_id:
//
//	不同站点可以有同名区域 ("东门" 在 A 园区和 B 园区都有) ⇒ 全局唯一会冲突.
//	⇒ 名称的唯一性范围 = 站点.
func (d *SpatialDAO) FindZoneByName(siteID, name string) (*Zone, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	z := &Zone{}
	var aliases string
	err := d.db.QueryRow(`
		SELECT id, site_id, parent_id, name, zone_type, description, aliases, created_at, updated_at
		FROM zones WHERE site_id = ? AND name = ? LIMIT 1`, siteID, name).Scan(
		&z.ID, &z.SiteID, &z.ParentID, &z.Name, &z.ZoneType, &z.Description,
		&aliases, &z.CreatedAt, &z.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find zone by name: %w", err)
	}
	z.Aliases = decodeAliases(aliases)
	return z, nil
}

// FindZoneByNameAnySite 按名称查区域, **不限定站点**.
//
// ★ 为什么需要 (而不是只用 FindZoneByName):
//
//	线上现状: cameras.location = "东门", 但 zones 表里可能还没有对应的 zone,
//	或者 zone 只挂在 site_id='' (未归属站点) 的默认站点下.
//	⇒ 迁移/兜底路径需要"按名字找到唯一那个".
//
//	★ 为什么多个同名时返回第一个而不是报错:
//
//	调用方 (Episode 落库) 只需要一个 zone_id 作为空间锚点.
//	⇒ 多站点同名 ⇒ 取排序后的第一个是**确定性的**且**足够用**;
//	  真正的歧义应在 UI 层暴露, 而不是让落库路径失败.
func (d *SpatialDAO) FindZoneByNameAnySite(name string) (*Zone, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	z := &Zone{}
	var aliases string
	err := d.db.QueryRow(`
		SELECT id, site_id, parent_id, name, zone_type, description, aliases, created_at, updated_at
		FROM zones WHERE name = ? ORDER BY site_id ASC, id ASC LIMIT 1`, name).Scan(
		&z.ID, &z.SiteID, &z.ParentID, &z.Name, &z.ZoneType, &z.Description,
		&aliases, &z.CreatedAt, &z.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find zone by name any site: %w", err)
	}
	z.Aliases = decodeAliases(aliases)
	return z, nil
}

// UpdateZone 更新区域的可变字段.
//
// ★ 为什么**不允许**改 id:
//
//	id 是外键目标 ⇒ 改 id 会让所有引用它的 camera / episode 悬空.
//	⇒ 改名 (name) 是允许的, 因为引用用的是 id.
func (d *SpatialDAO) UpdateZone(z *Zone) error {
	z.UpdatedAt = time.Now().Unix()
	aliases, err := json.Marshal(z.Aliases)
	if err != nil {
		return fmt.Errorf("marshal aliases for zone %s: %w", z.ID, err)
	}
	_, err = d.db.Exec(`
		UPDATE zones SET site_id = ?, parent_id = ?, name = ?, zone_type = ?,
		       description = ?, aliases = ?, updated_at = ?
		WHERE id = ?`,
		z.SiteID, z.ParentID, z.Name, z.ZoneType, z.Description,
		string(aliases), z.UpdatedAt, z.ID)
	if err != nil {
		return fmt.Errorf("update zone %s: %w", z.ID, err)
	}
	return nil
}

// ListZoneAliases 返回所有区域的 (名称 + 别名) 映射.
//
// ★ 为什么单独提供这个方法:
//
//	检索层的 "用户说的词 → 规范区域" 解析需要**扁平的**词表,
//	而 zones 表是**树形**的. 强行让检索层理解树 ⇒ 两层职责混乱.
//	⇒ 检索层只要扁平词表, 层级展开由本包负责.
func (d *SpatialDAO) ListZoneAliases() (map[string][]string, error) {
	zones, err := d.ListZones("")
	if err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(zones))
	for _, z := range zones {
		names := append([]string{z.Name}, z.Aliases...)
		for _, n := range names {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			out[n] = append(out[n], z.ID)
		}
	}
	return out, nil
}

// decodeAliases 解析 aliases JSON 列.
//
// ★ 为什么容错 (解析失败返回 nil 而不是报错):
//
//	aliases 是**增强信息**, 坏一行不该让整个区域列表查询失败.
//	⇒ 记日志 + 当作空别名.
func decodeAliases(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}
