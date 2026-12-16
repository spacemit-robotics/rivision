/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    hub_app.go
 * @Brief     :    Go management plane for rivision_hub. Exposes the hub_app
 *                  module so it can be embedded by external callers (e.g.
 *                  integration tests) as a library.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package hub_app is the Go management plane for rivision_hub.
//
// Responsibilities:
//   - HTTP/WS API for cameras, alerts, events, models, rules, search.
//   - Worker registry, federated search engine, LLM (llama-server) proxy.
//   - GB28181/RTSP/ONVIF media adapters.
//
// Does NOT handle:
//   - NPU inference (delegated to worker_ai on each node).
//   - llama-server lifecycle (delegated to hub_ai / systemd).
//   - Video decoding / encoding.
package hub_app
