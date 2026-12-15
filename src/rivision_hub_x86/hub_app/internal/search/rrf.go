/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    rrf.go
 * @Brief     :    Re-exports the shared RRF fusion helper for Hub-side search.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package search

import "github.com/rivision/rivision_hub/hub_app/pkg/searchproto"

// RRFFusion is the Hub-side alias for the shared searchproto.RRFFusion type.
type RRFFusion = searchproto.RRFFusion

// NewRRFFusion creates a new RRF fuser with the configured default k value.
func NewRRFFusion() *RRFFusion {
	return searchproto.NewRRFFusion()
}
