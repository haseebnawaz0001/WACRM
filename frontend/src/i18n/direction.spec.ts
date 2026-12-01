// @vitest-environment happy-dom
import { describe, it, expect, beforeEach, vi } from 'vitest'

describe('document direction (I18N-01)', () => {
  beforeEach(() => {
    vi.resetModules()
    localStorage.clear()
    document.documentElement.removeAttribute('dir')
    document.documentElement.removeAttribute('lang')
  })

  it('sets dir="rtl" at startup when the saved language is Arabic', async () => {
    localStorage.setItem('locale', 'ar')
    await import('./index')
    expect(document.documentElement.dir).toBe('rtl')
    expect(document.documentElement.getAttribute('lang')).toBe('ar')
  })

  it('switches dir both ways in setLocale', async () => {
    localStorage.setItem('locale', 'en')
    const { setLocale } = await import('./index')
    expect(document.documentElement.dir).toBe('ltr')

    setLocale('ar')
    expect(document.documentElement.dir).toBe('rtl')

    setLocale('en')
    expect(document.documentElement.dir).toBe('ltr')
  })

  it('treats regional variants of RTL languages as RTL', async () => {
    const { directionFor } = await import('./index')
    expect(directionFor('ar-SA')).toBe('rtl')
    expect(directionFor('ta')).toBe('ltr')
  })
})
