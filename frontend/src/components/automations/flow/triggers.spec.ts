import { describe, it, expect } from 'vitest'
import { triggerDefs } from './triggers'
import catalog from '../backend-catalog.json'

// The trigger forms are written here for the person building a rule, but which
// triggers exist and which settings each accepts is the engine's business
// (DUP-18). backend-catalog.json is generated from the Go catalog, and a Go
// test fails when it is stale, so this is the backend's word on it.
describe('trigger forms match the backend catalog', () => {
  const backend = new Map(catalog.triggers.map(t => [t.type, t]))

  it('offers exactly the triggers the backend has', () => {
    expect(triggerDefs.map(d => d.type).sort()).toEqual([...backend.keys()].sort())
  })

  it.each(triggerDefs.map(d => [d.type, d] as const))('%s asks for the settings the engine reads', (type, def) => {
    const keys = def.fields.map(f => f.key).sort()
    expect(keys).toEqual([...(backend.get(type)?.config_keys ?? [])].sort())
  })
})
