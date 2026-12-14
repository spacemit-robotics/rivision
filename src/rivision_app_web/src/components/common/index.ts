/*
 *------------------------------------------------------------------------------
 * Copyright 2026 SPACEMIT. All rights reserved.
 * BSD-style license.
 *
 * @File      :    components/common/index.ts
 * @Brief     :    Barrel for the design-system components. Import via `@/components/common` rather than individual paths.
 *------------------------------------------------------------------------------
 */
export { default as Button } from './Button/Button.vue'
export { default as ButtonGroup } from './ButtonGroup/ButtonGroup.vue'

// Input
export { default as Input } from './Input/Input.vue'
export { default as SearchInput } from './SearchInput/SearchInput.vue'

// Modal
export { default as Modal } from './Modal/Modal.vue'
export { default as Drawer } from './Drawer/Drawer.vue'

// Select
export { default as Select } from './Select/Select.vue'

// Table
export { default as Table } from './Table/Table.vue'
export type { TableColumn } from './Table/Table.vue'

// Card
export { default as Card } from './Card/Card.vue'
export { default as CardGrid } from './CardGrid/CardGrid.vue'

// Tag
export { default as Tag } from './Tag/Tag.vue'

// Badge
export { default as Badge } from './Badge/Badge.vue'
export { default as StatusDot } from './StatusDot/StatusDot.vue'

// Pagination
export { default as Pagination } from './Pagination/Pagination.vue'

// Empty
export { default as Empty } from './Empty/Empty.vue'

// Loading
export { default as Loading } from './Loading/Loading.vue'
export { default as Spinner } from './Loading/Spinner.vue'

// Progress
export { default as ProgressRing } from './Progress/ProgressRing.vue'
export { default as ProgressBar } from './Progress/ProgressBar.vue'

// Toast
export { default as Toast } from './Toast/Toast.vue'

// Tabs
export { default as Tabs } from './Tabs/Tabs.vue'
