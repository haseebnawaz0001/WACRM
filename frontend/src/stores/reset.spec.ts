// @vitest-environment happy-dom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { createPinia, setActivePinia, defineStore } from 'pinia'
import { createApp, ref, reactive } from 'vue'
import { storeResetPlugin, resetAllStores } from './reset'
import { useAuthStore } from './auth'
import { useContactsStore } from './contacts'

vi.mock('@/services/websocket', () => ({ wsService: { disconnect: vi.fn() } }))

const teardown = vi.fn()
const useSessionStore = defineStore('test-session', () => {
  const rows = ref<string[]>([])
  const byId = ref<Record<string, number>>({})
  const seen = reactive(new Set<string>())
  return { rows, byId, seen, teardown }
})

describe('store reset on logout', () => {
  beforeEach(() => {
    const pinia = createPinia()
    pinia.use(storeResetPlugin)
    // Pinia only applies plugins once installed in an app, as main.ts does.
    createApp({}).use(pinia)
    setActivePinia(pinia)
    localStorage.clear()
    teardown.mockClear()
  })

  it('puts every store back to its starting state', () => {
    const s = useSessionStore()
    s.rows.push('a', 'b')
    s.byId = { a: 1 }
    s.seen.add('x')

    resetAllStores()

    expect(s.rows).toEqual([])
    // Replaced, not merged: no key from the old session survives.
    expect(s.byId).toEqual({})
    expect(s.seen.size).toBe(0)
    expect(teardown).toHaveBeenCalledTimes(1)
  })

  it('clearAuth drops the previous user\'s contacts, messages and org override', () => {
    const auth = useAuthStore()
    const contacts = useContactsStore()
    auth.setAuth({ user: { id: 'u1', email: 'a@b.c', full_name: 'A', organization_id: 'o1' } })
    localStorage.setItem('selected_organization_id', 'o2')
    contacts.contacts = [{ id: 'c1' } as any]
    contacts.messages = [{ id: 'm1' } as any]
    contacts.searchQuery = 'john'

    auth.clearAuth()

    expect(auth.user).toBeNull()
    expect(contacts.contacts).toEqual([])
    expect(contacts.messages).toEqual([])
    expect(contacts.searchQuery).toBe('')
    expect(localStorage.getItem('selected_organization_id')).toBeNull()
    expect(localStorage.getItem('user')).toBeNull()
  })
})
