/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    manager_stream_snapshot_test.go
 * @Brief     :    GetStream / ListStreams 必须返回快照, 而不是管理器内部对象.
 *------------------------------------------------------------------------------
 */

package stream

import (
	"sync"
	"testing"
)

// newSnapshotTestManager 构造一个只用于快照测试的最小 Manager.
func newSnapshotTestManager(streams ...*Stream) *Manager {
	m := &Manager{streams: make(map[string]*Stream, len(streams))}
	for _, s := range streams {
		m.streams[s.ID] = s
	}
	return m
}

// TestGetStreamReturnsSnapshot: 修改返回值不得影响内部状态.
func TestGetStreamReturnsSnapshot(t *testing.T) {
	m := newSnapshotTestManager(&Stream{
		ID:           "cam-1",
		Status:       StreamStatusRunning,
		Config:       &StreamConfig{SampleFPS: 5},
		PlaybackURLs: map[string]string{"ws": "ws://a"},
	})

	got, ok := m.GetStream("cam-1")
	if !ok {
		t.Fatal("stream not found")
	}
	got.Status = StreamStatusError
	got.Config.SampleFPS = 99
	got.PlaybackURLs["ws"] = "ws://mutated"

	inner, _ := m.GetStream("cam-1")
	if inner.Status != StreamStatusRunning {
		t.Errorf("Status leaked: %v", inner.Status)
	}
	if inner.Config.SampleFPS != 5 {
		t.Errorf("Config leaked: %v", inner.Config.SampleFPS)
	}
	if inner.PlaybackURLs["ws"] != "ws://a" {
		t.Errorf("PlaybackURLs leaked: %v", inner.PlaybackURLs["ws"])
	}
}

// TestGetStreamMissing: 不存在的流返回 nil, false.
func TestGetStreamMissing(t *testing.T) {
	m := newSnapshotTestManager()
	if s, ok := m.GetStream("nope"); ok || s != nil {
		t.Fatalf("want (nil,false), got (%v,%v)", s, ok)
	}
}

// TestListStreamsReturnsSnapshots: 列表里的每个元素都必须是副本.
func TestListStreamsReturnsSnapshots(t *testing.T) {
	m := newSnapshotTestManager(
		&Stream{ID: "a", Status: StreamStatusRunning, Config: &StreamConfig{SampleFPS: 1}},
		&Stream{ID: "b", Status: StreamStatusStopped},
	)

	list := m.ListStreams()
	if len(list) != 2 {
		t.Fatalf("want 2 streams, got %d", len(list))
	}
	for _, s := range list {
		s.Status = StreamStatusError
		if s.Config != nil {
			s.Config.SampleFPS = 42
		}
	}

	inner, _ := m.GetStream("a")
	if inner.Status != StreamStatusRunning || inner.Config.SampleFPS != 1 {
		t.Fatalf("mutation leaked into manager: %+v", inner)
	}
}

// TestListStreamsConcurrentWithSerializer: 并发序列化副本时不得出现数据竞争.
//
// 对应真实缺陷: HTTP handler 与后台状态更新会同时遍历同一个 *Stream.
// 修复后每次查询都拿到独立副本, 因此并发读是安全的.
// 运行时加 -race 才真正有检查意义.
func TestListStreamsConcurrentWithSerializer(t *testing.T) {
	m := newSnapshotTestManager(&Stream{
		ID:           "cam-1",
		Status:       StreamStatusRunning,
		Config:       &StreamConfig{SampleFPS: 5},
		PlaybackURLs: map[string]string{"ws": "ws://a"},
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				for _, s := range m.ListStreams() {
					// 模拟序列化: 读取所有可变字段.
					_ = s.Status
					_ = s.UpdatedAt
					_ = s.Config.SampleFPS
					for k, v := range s.PlaybackURLs {
						_, _ = k, v
					}
					// 模拟 handler 补充播放地址.
					s.PlaybackURLs = map[string]string{"ws": "ws://b"}
				}
			}
		}()
	}
	wg.Wait()
}
