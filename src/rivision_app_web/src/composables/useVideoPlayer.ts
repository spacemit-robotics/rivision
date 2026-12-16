/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    composables/useVideoPlayer.ts
 * @Brief     :    Video playback state machine — play/pause/seek,
 *                 playback rate, looping. Used by replay + preview flows.
 *------------------------------------------------------------------------------
 */
import { ref, computed, watch, onUnmounted, type Ref } from 'vue'
import type { Detection } from '@/types'

export interface VideoPlayerState {
  playing: boolean
  paused: boolean
  loading: boolean
  error: string | null
  currentTime: number
  duration: number
  buffered: number
  volume: number
  muted: boolean
  playbackRate: number
  fullscreen: boolean
}

export interface VideoPlayerOptions {
  autoplay?: boolean
  muted?: boolean
  loop?: boolean
  controls?: boolean
  aspectRatio?: '16:9' | '4:3' | '1:1'
}

export function useVideoPlayer(
  videoRef: Ref<HTMLVideoElement | null>,
  options: VideoPlayerOptions = {}
) {
  const {
    autoplay = false,
    muted = false,
    loop = false,
    controls = true,
    aspectRatio = '16:9',
  } = options

  // 状态
  const state = ref<VideoPlayerState>({
    playing: false,
    paused: true,
    loading: true,
    error: null,
    currentTime: 0,
    duration: 0,
    buffered: 0,
    volume: 1,
    muted: muted,
    playbackRate: 1,
    fullscreen: false,
  })

  // 检测结果
  const detections = ref<Detection[]>([])

  // 源 URL
  const sourceUrl = ref<string | null>(null)

  // 加载视频
  const load = (url: string) => {
    if (!videoRef.value) return

    sourceUrl.value = url
    state.value.loading = true
    state.value.error = null

    videoRef.value.src = url
    videoRef.value.autoplay = autoplay
    videoRef.value.muted = muted
    videoRef.value.loop = loop
    videoRef.value.load()
  }

  // 播放
  const play = () => {
    videoRef.value?.play()
  }

  // 暂停
  const pause = () => {
    videoRef.value?.pause()
  }

  // 播放/暂停切换
  const togglePlay = () => {
    if (state.value.playing) {
      pause()
    } else {
      play()
    }
  }

  // 跳转
  const seek = (time: number) => {
    if (videoRef.value) {
      videoRef.value.currentTime = time
    }
  }

  // 设置音量
  const setVolume = (volume: number) => {
    state.value.volume = Math.max(0, Math.min(1, volume))
    if (videoRef.value) {
      videoRef.value.volume = state.value.volume
    }
  }

  // 静音切换
  const toggleMute = () => {
    state.value.muted = !state.value.muted
    if (videoRef.value) {
      videoRef.value.muted = state.value.muted
    }
  }

  // 设置播放速率
  const setPlaybackRate = (rate: number) => {
    state.value.playbackRate = rate
    if (videoRef.value) {
      videoRef.value.playbackRate = rate
    }
  }

  // 全屏切换
  const toggleFullscreen = async () => {
    const video = videoRef.value
    if (!video) return

    if (!document.fullscreenElement) {
      await video.parentElement?.requestFullscreen()
      state.value.fullscreen = true
    } else {
      await document.exitFullscreen()
      state.value.fullscreen = false
    }
  }

  // 截图
  const capture = (format: 'png' | 'jpeg' = 'jpeg', quality = 0.9): string | null => {
    const video = videoRef.value
    if (!video || !state.value.playing) return null

    const canvas = document.createElement('canvas')
    canvas.width = video.videoWidth
    canvas.height = video.videoHeight

    const ctx = canvas.getContext('2d')
    if (!ctx) return null

    ctx.drawImage(video, 0, 0)
    return canvas.toDataURL(`image/${format}`, quality)
  }

  // 下载截图
  const downloadCapture = (filename = 'capture.png') => {
    const dataUrl = capture('png')
    if (!dataUrl) return

    const link = document.createElement('a')
    link.href = dataUrl
    link.download = filename
    link.click()
  }

  // 更新检测结果
  const updateDetections = (newDetections: Detection[]) => {
    detections.value = newDetections
  }

  // 清除检测结果
  const clearDetections = () => {
    detections.value = []
  }

  // 设置事件监听
  const setupEventListeners = () => {
    const video = videoRef.value
    if (!video) return

    video.addEventListener('loadedmetadata', () => {
      state.value.duration = video.duration
      state.value.loading = false
    })

    video.addEventListener('play', () => {
      state.value.playing = true
      state.value.paused = false
    })

    video.addEventListener('pause', () => {
      state.value.playing = false
      state.value.paused = true
    })

    video.addEventListener('ended', () => {
      state.value.playing = false
      state.value.paused = true
    })

    video.addEventListener('timeupdate', () => {
      state.value.currentTime = video.currentTime
    })

    video.addEventListener('progress', () => {
      if (video.buffered.length > 0) {
        state.value.buffered = (video.buffered.end(0) / video.duration) * 100
      }
    })

    video.addEventListener('error', () => {
      state.value.error = '视频加载失败'
      state.value.loading = false
    })

    video.addEventListener('waiting', () => {
      state.value.loading = true
    })

    video.addEventListener('canplay', () => {
      state.value.loading = false
    })
  }

  // 监听 videoRef 变化
  watch(videoRef, (video) => {
    if (video) {
      setupEventListeners()
    }
  }, { immediate: true })

  // 清理
  onUnmounted(() => {
    pause()
    if (sourceUrl.value) {
      sourceUrl.value = null
    }
    clearDetections()
  })

  return {
    state,
    detections,
    sourceUrl,
    load,
    play,
    pause,
    togglePlay,
    seek,
    setVolume,
    toggleMute,
    setPlaybackRate,
    toggleFullscreen,
    capture,
    downloadCapture,
    updateDetections,
    clearDetections,
  }
}
