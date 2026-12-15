/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    utils/date.ts
 * @Brief     :    Date helpers — format / relative / range. Built on
 *                 dayjs with zh-cn locale + relativeTime plugin.
 *------------------------------------------------------------------------------
 */
import dayjs from 'dayjs'
import 'dayjs/locale/zh-cn'
import relativeTime from 'dayjs/plugin/relativeTime'

dayjs.locale('zh-cn')
dayjs.extend(relativeTime)

/**
 * 格式化日期
 */
export function formatDate(date: string | number | Date, format: string = 'YYYY-MM-DD HH:mm:ss'): string {
  return dayjs(date).format(format)
}

/**
 * 相对时间
 */
export function fromNow(date: string | number | Date): string {
  return dayjs(date).fromNow()
}

/**
 * 获取今天开始时间戳
 */
export function getTodayStart(): number {
  return dayjs().startOf('day').valueOf()
}

/**
 * 获取昨天开始时间戳
 */
export function getYesterdayStart(): number {
  return dayjs().subtract(1, 'day').startOf('day').valueOf()
}

/**
 * 获取本周开始时间戳
 */
export function getWeekStart(): number {
  return dayjs().startOf('week').valueOf()
}

/**
 * 获取本月开始时间戳
 */
export function getMonthStart(): number {
  return dayjs().startOf('month').valueOf()
}
