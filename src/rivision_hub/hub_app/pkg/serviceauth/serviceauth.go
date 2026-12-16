/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    serviceauth.go
 * @Brief     :    Shared service-identity token for Hub -> Worker requests.
 *------------------------------------------------------------------------------
 */

// Package serviceauth carries the shared secret the Hub presents to the
// Worker management API.
//
// Why a package-level value: every outbound call to a Worker (stream
// create/release, rule program assign/eval, search, episode) is made from a
// different component, and each one builds its own *http.Request. Threading a
// token through every constructor would touch a dozen signatures for one
// constant. The token is process-wide configuration, set once at boot, and
// read-only afterwards, so a package-level value is the right shape.
//
// The Worker side enforces it (see rivision_worker/internal/serviceauth).
package serviceauth

import (
	"net/http"
	"os"
	"strings"
)

// HeaderToken is the header the Worker reads. Authorization: Bearer is also
// accepted on the Worker side, but a dedicated header avoids colliding with
// user JWTs on shared code paths.
const HeaderToken = "X-Rivision-Service-Token"

// EnvToken overrides the configured token.
const EnvToken = "RIVISION_WORKER_SERVICE_TOKEN"

var token string

// SetToken installs the process-wide token. Empty disables it.
func SetToken(t string) { token = strings.TrimSpace(t) }

// Token returns the configured token (may be empty).
func Token() string { return token }

// InitFromEnv overrides the token from EnvToken when set.
func InitFromEnv() {
	if v := os.Getenv(EnvToken); v != "" {
		SetToken(v)
	}
}

// Apply sets the service-identity header on an outbound request when a token
// is configured. Safe to call on every request.
func Apply(req *http.Request) {
	if req == nil || token == "" {
		return
	}
	req.Header.Set(HeaderToken, token)
}
