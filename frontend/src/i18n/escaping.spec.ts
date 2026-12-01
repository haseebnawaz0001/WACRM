import { describe, it, expect } from 'vitest'
import { createI18n } from 'vue-i18n'
import en from './locales/en.json'
import ar from './locales/ar.json'
import es from './locales/es.json'
import pt from './locales/pt.json'
import hi from './locales/hi.json'
import ta from './locales/ta.json'

/**
 * vue-i18n compiles every message: a bare `|` splits it into plural forms and
 * `{`, `}`, `@`, `$` start syntax, so a hint that means a literal character has
 * to say it as a literal interpolation such as {'|'}. These render the strings
 * the way the UI does and check the literal characters survive.
 */
const locales = { en, ar, es, pt, hi, ta }

describe('messages with literal special characters', () => {
  const i18n = createI18n({ legacy: false, locale: 'en', fallbackLocale: 'en', messages: locales as any })
  const t = i18n.global.t

  it('en: options hint reads exactly as written', () => {
    i18n.global.locale.value = 'en'
    expect(t('contactFields.optionsHint')).toBe('One choice per line, as value or value|Label.')
  })

  for (const locale of Object.keys(locales)) {
    it(`${locale}: options hint keeps the value|Label separator`, () => {
      i18n.global.locale.value = locale as any
      const text = t('contactFields.optionsHint')
      expect(text).toMatch(/\S\|\S/)
      expect(text).not.toContain("{'")
    })

    it(`${locale}: regex placeholder renders as a whole regex`, () => {
      i18n.global.locale.value = locale as any
      expect(t('flowBuilder.validationRegexPlaceholder')).toBe('^[A-Za-z ]+$')
    })
  }
})
