/**
 * Puts every Pinia store back to how it started, so nothing from one user's
 * session is on screen for the next person to log in on the same tab
 * (review FE-09).
 *
 * Setup stores have no built-in `$reset`, so this plugin records each store's
 * starting state when it is created. A store that holds live resources (a
 * call, a socket subscription) can expose a `teardown()` action, which runs
 * before its state is reset.
 */
import { getActivePinia, type Pinia, type PiniaPluginContext, type StateTree } from 'pinia'

type Snapshot = Record<string, { kind: 'map' | 'set' } | { kind: 'value'; json: string }>

const initialStates = new Map<string, Snapshot>()

function snapshot(state: StateTree): Snapshot {
  const out: Snapshot = {}
  for (const key of Object.keys(state)) {
    const value = state[key]
    if (value instanceof Map) out[key] = { kind: 'map' }
    else if (value instanceof Set) out[key] = { kind: 'set' }
    else {
      try {
        out[key] = { kind: 'value', json: JSON.stringify(value ?? null) }
      } catch {
        // Not serialisable (a DOM object, a stream): left alone on reset.
      }
    }
  }
  return out
}

export function storeResetPlugin({ store }: PiniaPluginContext) {
  if (!initialStates.has(store.$id)) {
    initialStates.set(store.$id, snapshot(store.$state))
  }
}

/** Resets every store that has been used so far. */
export function resetAllStores(pinia: Pinia | undefined = getActivePinia()) {
  if (!pinia) return
  const stores = (pinia as any)._s as Map<string, any> | undefined
  if (!stores) return
  for (const store of stores.values()) {
    try {
      if (typeof store.teardown === 'function') store.teardown()
    } catch {
      // A failed teardown must not stop the rest of the reset.
    }
    const initial = initialStates.get(store.$id)
    if (!initial) continue
    store.$patch((state: StateTree) => {
      for (const [key, entry] of Object.entries(initial)) {
        if (entry.kind !== 'value') {
          ;(state[key] as Map<unknown, unknown> | Set<unknown>)?.clear?.()
        } else {
          state[key] = JSON.parse(entry.json)
        }
      }
    })
  }
}
