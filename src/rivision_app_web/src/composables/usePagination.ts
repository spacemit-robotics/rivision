/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    composables/usePagination.ts
 * @Brief     :    Generic pagination helper — page / pageSize / total /
 *                 loadMore wiring. Generic over the row type T.
 *------------------------------------------------------------------------------
 */
import { ref, onMounted, onUnmounted } from 'vue'

/**
 * 分页 Hook
 */
export function usePagination<T>(initialPage: number = 1, initialPageSize: number = 20) {
  const page = ref(initialPage)
  const pageSize = ref(initialPageSize)
  const total = ref(0)
  const loading = ref(false)

  const totalPages = computed(() => Math.ceil(total.value / pageSize.value))

  const hasNextPage = computed(() => page.value < totalPages.value)
  const hasPrevPage = computed(() => page.value > 1)

  const nextPage = () => {
    if (hasNextPage.value) {
      page.value++
    }
  }

  const prevPage = () => {
    if (hasPrevPage.value) {
      page.value--
    }
  }

  const goToPage = (p: number) => {
    if (p >= 1 && p <= totalPages.value) {
      page.value = p
    }
  }

  const reset = () => {
    page.value = initialPage
    total.value = 0
  }

  const setPageSize = (size: number) => {
    pageSize.value = size
    page.value = 1
  }

  return {
    page,
    pageSize,
    total,
    totalPages,
    loading,
    hasNextPage,
    hasPrevPage,
    nextPage,
    prevPage,
    goToPage,
    reset,
    setPageSize,
  }
}

import { computed, type Ref } from 'vue'
