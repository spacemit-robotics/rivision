/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    location_resolver.go
 * @Brief     :    位置 → 摄像头 ID 解析器 (方案 B, 2026-10-21).
 *                  前端 location chip (📍 前区) 选中后, 由本解析器展开成 CameraIDs,
 *                  下游 Agent / SearchEngine 无需感知"位置"概念.
 * @History   :
 *    2026-10-21 Initial: 方案 B — 位置与摄像头解耦
 *------------------------------------------------------------------------------
 */

package api

import (
	"strings"

	"github.com/rivision/rivision_hub/hub_app/internal/chat"
	"github.com/rivision/rivision_hub/hub_app/internal/storage"
)

// daoLocationResolver 基于 CameraDAO 的位置解析器 (生产实现).
//
// ★ 为什么用 **精确匹配** 而不是 ListByLocation 的 LIKE 模糊匹配:
//
//	ListByLocation (LIKE '%keyword%') 是为 **自然语言意图解析** 设计的 ——
//	用户说"东门", 系统要能命中 "东门A" / "东门CAM-01" / "东门附近",
//	属于"尽力而为的猜测"。
//
//	但本解析器处理的是 **用户显式选择**: 用户在 UI 上点了 "前区" 这个 location chip,
//	语义是精确的 ——"我要查 location 字段正好等于 '前区' 的摄像头"。
//	如果用 LIKE, 选 "前区" 会误命中 "前区收银台" / "前区A" 等其他 location 值,
//	造成"用户选了 1 个位置, 实际查了 3 个位置"的范围越权.
type daoLocationResolver struct {
	dao *storage.CameraDAO
}

// CameraIDsByLocation 实现 chat.LocationResolver.
//
// 位置不存在时返回 (空切片, nil error) —— 调用方 (ChatRouter.resolveLocations)
// 会跳过该位置, 不中断整个请求. 这样"位置配置变了 / 摄像头被删了"不会导致查询报错.
func (r *daoLocationResolver) CameraIDsByLocation(location string) ([]string, error) {
	if r == nil || r.dao == nil {
		return nil, nil
	}
	loc := strings.TrimSpace(location)
	if loc == "" {
		return nil, nil
	}
	return r.dao.ListByLocationExact(loc)
}

// NewLocationResolver 构造基于 CameraDAO 的位置解析器.
//
// dao 为 nil 时返回 nil (调用方跳过注入 → locations 字段被忽略, 行为与老版本一致).
func NewLocationResolver(dao *storage.CameraDAO) chat.LocationResolver {
	if dao == nil {
		return nil
	}
	return &daoLocationResolver{dao: dao}
}
