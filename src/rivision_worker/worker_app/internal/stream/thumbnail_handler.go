/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    thumbnail_handler.go
 * @Brief     :    Serves alarm thumbnail images via HTTP. Worker stores
 *                 alarm.enriched clean_snapshot as a local filesystem path
 *                 (e.g. /var/lib/vision-taskd/alarms/cam-xxx/uuid.jpg) which
 *                 is not directly fetchable from a browser. The Hub acts as
 *                 a proxy: GET /api/v1/alerts/:id/thumbnail → Hub calls this
 *                 handler → worker reads the local file and streams JPEG bytes.
 * @History   :
 *    2026-09-03 P3-FIX: initial implementation to support Hub thumbnail proxy.
 *------------------------------------------------------------------------------
 */

package stream

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rivision/rivision_worker/worker_app/pkg/logger"
)

// HandleThumbnail serves an alarm thumbnail image.
// GET /api/v1/thumbnail?path=/var/lib/vision-taskd/alarms/xxx.jpg
//
// Security: path must be under one of the allowed roots:
//   - /var/lib/vision-taskd/alarms/
//   - /var/lib/rivision/alarms/
//
// This prevents accidental or malicious directory traversal.
func (m *Manager) HandleThumbnail(c *gin.Context) {
	path := c.Query("path")
	if path == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "path query param required"})
		return
	}

	// 1) Allowlist check: path must be under known alarm snapshot root
	allowedRoots := []string{
		"/var/lib/vision-taskd/alarms/",
		"/var/lib/rivision/alarms/",
	}
	cleanPath := filepath.Clean(path)
	allowed := false
	for _, root := range allowedRoots {
		if strings.HasPrefix(cleanPath, root) {
			allowed = true
			break
		}
	}
	if !allowed {
		c.JSON(http.StatusForbidden, gin.H{
			"error":         "path not under allowed alarm root",
			"path":          cleanPath,
			"allowed_roots": allowedRoots,
		})
		return
	}

	// 2) Open the file
	f, err := os.Open(cleanPath)
	if err != nil {
		if os.IsNotExist(err) {
			c.JSON(http.StatusNotFound, gin.H{"error": "thumbnail not found", "path": cleanPath})
			return
		}
		logger.Warn().Err(err).Str("path", cleanPath).Msg("failed to open thumbnail")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "open failed", "detail": err.Error()})
		return
	}
	defer f.Close()

	// 3) Get file info for size (Content-Length)
	stat, err := f.Stat()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "stat failed", "detail": err.Error()})
		return
	}

	// 4) Determine content type by extension
	contentType := "image/jpeg"
	switch strings.ToLower(filepath.Ext(cleanPath)) {
	case ".png":
		contentType = "image/png"
	case ".webp":
		contentType = "image/webp"
	case ".gif":
		contentType = "image/gif"
	case ".jpg", ".jpeg":
		contentType = "image/jpeg"
	}

	// 5) Stream file bytes via io.Copy
	c.Header("Content-Type", contentType)
	c.Header("Content-Length", itoa(stat.Size()))
	c.Header("Cache-Control", "public, max-age=60")
	c.Status(http.StatusOK)
	if _, err := io.Copy(c.Writer, f); err != nil {
		logger.Warn().Err(err).Str("path", cleanPath).Msg("failed to stream thumbnail")
	}
}

// itoa is a small helper to convert int64 to string without importing strconv.
func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	negative := false
	if n < 0 {
		negative = true
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if negative {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
