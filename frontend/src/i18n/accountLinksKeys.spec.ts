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

// The reset-password and confirm-email pages, and the reset-link controls on
// the user page (review SEC-10), must be translated in every locale.
const files = [
  '../views/auth/ResetPasswordView.vue',
  '../views/auth/ConfirmEmailView.vue',
  '../views/settings/UserDetailView.vue',
]
const keys = [...new Set(files.flatMap(file => {
  const source = readFileSync(fileURLToPath(new URL(file, import.meta.url)), 'utf-8')
  return [...source.matchAll(/\bt\('(accountLinks\.[a-zA-Z]+)'/g)].map(m => m[1])
}))]

const locales = { en, ar, es, pt, hi, ta } as Record<string, Record<string, any>>

describe('account link pages', () => {
  it('use the accountLinks section', () => {
    expect(keys.length).toBeGreaterThan(15)
  })

  for (const [code, messages] of Object.entries(locales)) {
    it(`has every key in ${code}, with its placeholders filled`, () => {
      const i18n = createI18n({ legacy: false, locale: code, messages: { [code]: messages } })
      for (const key of keys) {
        const text = i18n.global.t(key, { email: 'ada@example.com', name: 'Ada', expires: 'tomorrow' })
        expect(text, key).not.toBe(key)
        expect(text, key).not.toMatch(/\{(email|name|expires)\}/)
      }
    })
  }
})
