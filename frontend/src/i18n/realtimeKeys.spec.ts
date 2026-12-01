// @vitest-environment node
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'
import { createI18n } from 'vue-i18n'
import en from './locales/en.json'
import ar from './locales/ar.json'
import es from './locales/es.json'
import pt from './locales/pt.json'
import hi from './locales/hi.json'
import ta from './locales/ta.json'

// The WebSocket service raises its toasts outside any component, through
// i18n.global.t. Every key it uses must exist in all six locales, or a toast
// shows its key instead of a sentence (review batch N, G2 follow-up).
const source = readFileSync(
  fileURLToPath(new URL('../services/websocket.ts', import.meta.url)),
  'utf-8'
)
const keys = [...new Set([...source.matchAll(/\bt\('([a-zA-Z.]+)'/g)].map(m => m[1]))]

const locales = { en, ar, es, pt, hi, ta } as Record<string, Record<string, any>>

function lookup(messages: Record<string, any>, key: string): unknown {
  return key.split('.').reduce<any>((node, part) => (node == null ? node : node[part]), messages)
}

describe('websocket toasts', () => {
  it('uses translated keys, not English literals', () => {
    expect(keys.length).toBeGreaterThan(10)
    expect(source).not.toMatch(/toast\.\w+\('[A-Z]/)
    expect(source).not.toMatch(/label: '[A-Z]/)
    expect(source).not.toContain('toLocaleTimeString')
  })

  for (const [code, messages] of Object.entries(locales)) {
    it(`has every key in ${code}`, () => {
      const missing = keys.filter(key => typeof lookup(messages, key) !== 'string')
      expect(missing).toEqual([])
    })

    it(`fills the placeholders in ${code}`, () => {
      const i18n = createI18n({ legacy: false, locale: code, messages: { [code]: messages } })
      const text = i18n.global.t('realtime.newTransferDesc', { name: 'Ada' })
      expect(text).toContain('Ada')
      expect(text).not.toContain('{name}')
    })
  }
})
