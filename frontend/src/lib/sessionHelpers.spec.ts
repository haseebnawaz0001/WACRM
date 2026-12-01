// @vitest-environment happy-dom
import { describe, it, expect } from 'vitest'
import { shouldReloadForStorageChange } from './crossTab'
import { iceServersExpiry } from '@/stores/calling'
import { firstAccessiblePath } from '@/components/layout/navigation'

describe('shouldReloadForStorageChange (FE-10)', () => {
  it('reloads when another tab switches org or logs out', () => {
    expect(shouldReloadForStorageChange({ key: 'selected_organization_id', oldValue: 'a', newValue: 'b' })).toBe(true)
    expect(shouldReloadForStorageChange({ key: 'user', oldValue: '{}', newValue: null })).toBe(true)
    expect(shouldReloadForStorageChange({ key: null, oldValue: null, newValue: null })).toBe(true)
  })
  it('ignores unrelated or unchanged keys', () => {
    expect(shouldReloadForStorageChange({ key: 'selected_organization_id', oldValue: 'a', newValue: 'a' })).toBe(false)
    expect(shouldReloadForStorageChange({ key: 'user', oldValue: '{}', newValue: '{"x":1}' })).toBe(false)
    expect(shouldReloadForStorageChange({ key: 'theme', oldValue: 'a', newValue: 'b' })).toBe(false)
  })
})

describe('iceServersExpiry (FE-16)', () => {
  const now = 1_700_000_000_000
  it('caches plain servers for ten minutes', () => {
    expect(iceServersExpiry([{ urls: 'stun:x' }], now)).toBe(now + 10 * 60 * 1000)
  })
  it('expires a minute before time-limited TURN credentials do', () => {
    const expiresAt = now / 1000 + 300
    expect(iceServersExpiry([{ urls: 'turn:x', username: `${expiresAt}:agent`, credential: 'c' }], now))
      .toBe(expiresAt * 1000 - 60 * 1000)
  })
})

describe('firstAccessiblePath (FED-06)', () => {
  it('follows sidebar order', () => {
    expect(firstAccessiblePath(p => p === 'analytics')).toBe('/')
  })
  it('falls back to Home, which needs no permission', () => {
    expect(firstAccessiblePath(p => p === 'audit_logs')).toBe('/home')
  })
})
