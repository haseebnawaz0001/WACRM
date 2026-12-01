/**
 * The board's "Contacts who match" filter (review batch K follow-up).
 *
 * The board API takes `contact_filter` as a JSON contactquery filter on the
 * query string, the same tree segments and dashboard widgets build with
 * FilterBuilder. These helpers keep the encoding in one place.
 */
import type { FilterNode } from '@/services/api'

export function emptyContactFilter(): FilterNode {
  return { op: 'and', rules: [] }
}

/** Counts the conditions in a filter tree, groups included. */
export function countContactRules(node: FilterNode | null | undefined): number {
  if (!node) return 0
  if (node.field) return 1
  return (node.rules ?? []).reduce((sum, child) => sum + countContactRules(child), 0)
}

/**
 * The query-string value for a filter, or undefined when it has no
 * conditions, so an empty filter leaves the parameter off altogether.
 */
export function contactFilterParam(node: FilterNode | null | undefined): string | undefined {
  if (!node || countContactRules(node) === 0) return undefined
  return JSON.stringify(node)
}
