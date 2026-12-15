/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    errors.go
 * @Brief     :    Defines unified API error codes, error response bodies and helpers.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// ErrorCode 统一错误码。所有 API 出错时必须返回下列错误码之一。
//
// 设计原则：
//   - 错误码是稳定的字符串契约，前端可基于 code 编程
//   - HTTP 状态码是补充语义（4xx 客户端错误，5xx 服务端错误）
//   - message 是给开发者看的文本，可国际化但应保持英文，便于日志检索
type ErrorCode string

const (
	// 通用
	ErrInvalidRequest    ErrorCode = "INVALID_REQUEST"     // 400 请求体格式错误
	ErrUnauthorized      ErrorCode = "UNAUTHORIZED"        // 401 未认证
	ErrForbidden         ErrorCode = "FORBIDDEN"           // 403 已认证但无权限
	ErrNotFound          ErrorCode = "NOT_FOUND"           // 404 资源不存在
	ErrConflict          ErrorCode = "CONFLICT"            // 409 状态冲突
	ErrInternal          ErrorCode = "INTERNAL_ERROR"      // 500 内部错误
	ErrUnavailable       ErrorCode = "SERVICE_UNAVAILABLE" // 503 服务不可用
	ErrTimeout           ErrorCode = "TIMEOUT"             // 504 超时

	// 节点/Worker
	ErrWorkerNotFound      ErrorCode = "WORKER_NOT_FOUND"
	ErrWorkerOffline       ErrorCode = "WORKER_OFFLINE"
	ErrWorkerAuthFailed    ErrorCode = "WORKER_AUTH_FAILED"
	ErrWorkerCapacity      ErrorCode = "WORKER_CAPACITY_EXCEEDED"
	ErrWorkerVersion       ErrorCode = "WORKER_VERSION_INCOMPATIBLE"

	// 流/Stream
	ErrStreamNotFound      ErrorCode = "STREAM_NOT_FOUND"
	ErrStreamAlreadyExists ErrorCode = "STREAM_ALREADY_EXISTS"
	ErrStreamStartFailed   ErrorCode = "STREAM_START_FAILED"
	ErrStreamSourceFailed  ErrorCode = "STREAM_SOURCE_FAILED"

	// 模型
	ErrModelNotFound   ErrorCode = "MODEL_NOT_FOUND"
	ErrModelLoadFailed ErrorCode = "MODEL_LOAD_FAILED"

	// 搜索
	ErrSearchTimeout          ErrorCode = "SEARCH_TIMEOUT"
	ErrSearchIndexUnavailable ErrorCode = "SEARCH_INDEX_UNAVAILABLE"

	// 告警
	ErrAlertNotFound ErrorCode = "ALERT_NOT_FOUND"
)

// ErrorBody 是统一的错误响应体。
//
// JSON 形态：
//   {
//     "success":   false,
//     "error": {
//       "code":       "WORKER_NOT_FOUND",
//       "message":    "worker worker-001 is not registered",
//       "details":    { ... },        // 可选
//       "request_id": "req-xxx"       // 可选
//     }
//   }
type ErrorBody struct {
	Code      ErrorCode              `json:"code"`
	Message   string                 `json:"message"`
	Details   map[string]interface{} `json:"details,omitempty"`
	RequestID string                 `json:"request_id,omitempty"`
}

// ErrorResponse 统一错误响应顶层结构。
type ErrorResponse struct {
	Success bool       `json:"success"`
	Error   ErrorBody  `json:"error"`
}

// SendError 统一发送错误响应。
//
// 参数：
//   - c:           gin.Context
//   - httpStatus:  HTTP 状态码 (400/401/403/404/409/500/503/504)
//   - code:        业务错误码
//   - message:     错误消息
//   - details:     可选详情
func SendError(c *gin.Context, httpStatus int, code ErrorCode, message string, details map[string]interface{}) {
	reqID, _ := c.Get("request_id")
	rid, _ := reqID.(string)
	body := ErrorResponse{
		Success: false,
		Error: ErrorBody{
			Code:      code,
			Message:   message,
			Details:   details,
			RequestID: rid,
		},
	}
	c.JSON(httpStatus, body)
}

// SendErrorSimple is a convenience wrapper for SendError without details.
func SendErrorSimple(c *gin.Context, httpStatus int, code ErrorCode, message string) {
	SendError(c, httpStatus, code, message, nil)
}

// SendInvalidRequest is a shortcut for INVALID_REQUEST.
func SendInvalidRequest(c *gin.Context, err error) {
	SendErrorSimple(c, http.StatusBadRequest, ErrInvalidRequest, err.Error())
}

// SendInternal is a shortcut for INTERNAL_ERROR.
func SendInternal(c *gin.Context, err error) {
	SendErrorSimple(c, http.StatusInternalServerError, ErrInternal, err.Error())
}