/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    stores/camera.ts
 * @Brief     :    Camera store — list, grouping, selection, live
 *                 status. The single source of truth that every
 *                 camera-aware widget subscribes to.
 *------------------------------------------------------------------------------
 */
import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { Camera, CameraGroup } from '@/types'
import { camerasApi } from '@/api'

export const useCameraStore = defineStore('camera', () => {
  // State
  const cameras = ref<Camera[]>([])
  const groups = ref<CameraGroup[]>([])
  const selectedCameraId = ref<string | null>(null)
  const loading = ref(false)
  const error = ref<string | null>(null)
  const todaySearchCount = ref<number>(0)

  // Getters
  const onlineCameras = computed(() => cameras.value.filter((c) => c.status === 'online'))
  const offlineCameras = computed(() => cameras.value.filter((c) => c.status === 'offline'))
  const cameraCount = computed(() => cameras.value.length)
  const onlineCount = computed(() => onlineCameras.value.length)
  const selectedCamera = computed(() => cameras.value.find((c) => c.id === selectedCameraId.value))

  const camerasByArea = computed(() => {
    const grouped: Record<string, Camera[]> = {}
    cameras.value.forEach((camera) => {
      const area = camera.groupId || '未分组'
      if (!grouped[area]) {
        grouped[area] = []
      }
      grouped[area].push(camera)
    })
    return grouped
  })

  // 从 localStorage 加载
  function loadFromStorage() {
    const stored = localStorage.getItem('cameras')
    if (stored) {
      try {
        cameras.value = JSON.parse(stored)
      } catch (e) {
        console.warn('Failed to parse cameras from localStorage')
      }
    }
  }

  // 保存到 localStorage
  function saveToStorage() {
    localStorage.setItem('cameras', JSON.stringify(cameras.value))
  }

  // Actions
  async function fetchCameras() {
    loading.value = true
    error.value = null

    try {
      const response = await camerasApi.getAllCameras()
      cameras.value = response
      saveToStorage()
    } catch (e) {
      // API 不可用，从 localStorage 加载
      console.warn('API 不可用，从本地存储加载')
      loadFromStorage()
      // API 失败时保持 cameras.value 原值（可能是空数组）
      // 不再使用模拟数据
    } finally {
      loading.value = false
    }
  }

  async function fetchGroups() {
    try {
      groups.value = await camerasApi.getCameraGroups()
    } catch (e) {
      console.error('Failed to fetch camera groups:', e)
    }
  }

  async function getCamera(id: string) {
    return camerasApi.getCamera(id)
  }

  async function createCamera(data: Parameters<typeof camerasApi.createCamera>[0]) {
    try {
      const camera = await camerasApi.createCamera(data)
      cameras.value.push(camera)
      saveToStorage()
      return camera
    } catch (e) {
      // API 不可用，抛出错误
      console.error('API 不可用，创建摄像头失败:', e)
      throw new Error('无法创建摄像头：API 服务不可用')
    }
  }

  async function updateCamera(data: Parameters<typeof camerasApi.updateCamera>[0]) {
    try {
      const camera = await camerasApi.updateCamera(data)
      const index = cameras.value.findIndex((c) => c.id === data.id)
      if (index !== -1) {
        cameras.value[index] = camera
      }
      saveToStorage()
      return camera
    } catch (e) {
      // API 不可用，使用本地更新
      console.warn('API 不可用，使用本地存储更新')
      const index = cameras.value.findIndex((c) => c.id === data.id)
      if (index !== -1) {
        cameras.value[index] = { ...cameras.value[index], ...data, updatedAt: new Date().toISOString() }
      }
      saveToStorage()
      return cameras.value[index]
    }
  }

  async function deleteCamera(id: string) {
    try {
      await camerasApi.deleteCamera(id)
    } catch (e) {
      console.warn('API 不可用，使用本地存储删除')
    }
    cameras.value = cameras.value.filter((c) => c.id !== id)
    saveToStorage()
  }

  function selectCamera(id: string | null) {
    selectedCameraId.value = id
  }

  function updateCameraStatus(id: string, status: Camera['status']) {
    const index = cameras.value.findIndex((c) => c.id === id)
    if (index !== -1) {
      // 替换而非 mutation: 创建新对象 + 替换数组元素, 确保 Vue 3/Pinia 响应式更新.
      const oldCamera = cameras.value[index]
      if (oldCamera.status !== status) {
        cameras.value[index] = { ...oldCamera, status }
        saveToStorage()
      }
    }
  }

  return {
    // State
    cameras,
    groups,
    selectedCameraId,
    loading,
    error,
    todaySearchCount,
    // Getters
    onlineCameras,
    offlineCameras,
    cameraCount,
    onlineCount,
    selectedCamera,
    camerasByArea,
    // Actions
    fetchCameras,
    fetchGroups,
    getCamera,
    createCamera,
    updateCamera,
    deleteCamera,
    selectCamera,
    updateCameraStatus,
  }
})
