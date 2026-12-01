import { describe, expect, it } from 'vitest'
import { contactFilterParam, countContactRules, emptyContactFilter } from './boardContactFilter'

describe('board contact filter', () => {
  it('leaves the parameter off when there are no conditions', () => {
    expect(contactFilterParam(emptyContactFilter())).toBeUndefined()
    expect(contactFilterParam({ op: 'and', rules: [{ op: 'or', rules: [] }] })).toBeUndefined()
    expect(contactFilterParam(null)).toBeUndefined()
  })

  it('counts conditions inside nested groups', () => {
    const node = {
      op: 'and' as const,
      rules: [
        { field: 'tags', operator: 'contains_any', value: ['vip'] },
        { op: 'or' as const, rules: [{ field: 'lifecycle_stage', operator: 'eq', value: 'lead' }, { field: 'name', operator: 'contains', value: 'a' }] }
      ]
    }
    expect(countContactRules(node)).toBe(3)
  })

  it('encodes the tree as JSON the backend parses', () => {
    const node = { op: 'and' as const, rules: [{ field: 'tags', operator: 'contains_any', value: ['vip'] }] }
    const param = contactFilterParam(node)
    expect(param).toBeDefined()
    expect(JSON.parse(param!)).toEqual(node)
    // URLSearchParams, which the service's toQuery uses, round-trips it.
    const qs = new URLSearchParams({ contact_filter: param! }).toString()
    expect(new URLSearchParams(qs).get('contact_filter')).toBe(param)
  })
})
