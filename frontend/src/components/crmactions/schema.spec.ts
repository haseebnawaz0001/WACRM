import { describe, it, expect } from 'vitest'
import { actionFields, actionGroups } from './schema'
import catalog from '../automations/backend-catalog.json'

interface BackendField {
  key: string
  kind: string
  required?: boolean
  when?: Record<string, string>
  options?: string[]
}

// schema.ts describes how to ask for each action's settings. What is required,
// when, and which choices exist is the engine's call (DUP-18):
// backend-catalog.json is generated from crmactions.Schemas, and a Go test
// fails when it is stale and when Validate disagrees with it.
const backend = catalog.action_fields as Record<string, BackendField[]>

describe('action forms match the backend schema', () => {
  it('describes exactly the actions the backend has', () => {
    expect(Object.keys(actionFields).sort()).toEqual(Object.keys(backend).sort())
    const grouped = actionGroups.flatMap(g => g.types).sort()
    expect(grouped).toEqual(Object.keys(backend).sort())
  })

  it.each(Object.keys(actionFields))('%s only offers settings the action reads', type => {
    const known = new Set(backend[type].map(f => f.key))
    for (const field of actionFields[type]) {
      expect(known.has(field.key), `${type}.${field.key}`).toBe(true)
    }
  })

  it.each(Object.keys(backend))('%s marks the same settings required, under the same conditions', type => {
    const mine = new Map(actionFields[type].map(f => [f.key, f]))
    for (const field of backend[type]) {
      if (!field.required) continue
      const ui = mine.get(field.key)
      expect(ui, `${type}.${field.key} is required but not offered`).toBeDefined()
      expect(ui!.required, `${type}.${field.key} should be required`).toBe(true)
      if (field.when) {
        // Shown (and so required) when the backend's condition holds...
        expect(ui!.showIf?.(field.when) ?? true, `${type}.${field.key} when ${JSON.stringify(field.when)}`).toBe(true)
        // ...and hidden when it does not.
        expect(ui!.showIf, `${type}.${field.key} is only required sometimes`).toBeDefined()
        const otherwise = Object.fromEntries(Object.keys(field.when).map(k => [k, '__other__']))
        expect(ui!.showIf!(otherwise), `${type}.${field.key} outside its condition`).toBe(false)
      } else {
        expect(ui!.showIf, `${type}.${field.key} is always required`).toBeUndefined()
      }
    }
    for (const field of actionFields[type]) {
      if (!field.required) continue
      const server = backend[type].find(f => f.key === field.key)
      expect(server?.required, `${type}.${field.key} is required here but not by the engine`).toBe(true)
    }
  })

  it.each(Object.keys(backend))('%s offers the choices the engine accepts', type => {
    for (const field of backend[type]) {
      if (!field.options) continue
      const ui = actionFields[type].find(f => f.key === field.key)
      if (!ui?.options) continue
      expect([...ui.options].sort(), `${type}.${field.key}`).toEqual([...field.options].sort())
    }
  })
})
