/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    errors.go
 * @Brief     :    Sentinel errors used by the worker registry package.
 * @History   :
 *    2026-08-10 注释补全
 *------------------------------------------------------------------------------
 */

// Package worker provides worker node registry and management.
package worker

import "errors"

var (
	// ErrWorkerNotFound is returned when a worker is not found.
	ErrWorkerNotFound = errors.New("worker not found")

	// ErrNoWorkersAvailable is returned when no workers are available.
	ErrNoWorkersAvailable = errors.New("no workers available")

	// ErrWorkerChannelFull is returned when a worker has no available channels.
	ErrWorkerChannelFull = errors.New("worker channel full")

	// ErrStreamNotFound is returned when a stream assignment is not found.
	ErrStreamNotFound = errors.New("stream not found")
)
