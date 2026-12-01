// @vitest-environment happy-dom
import { describe, it, expect, beforeEach } from 'vitest'
import { i18n } from '@/i18n'
import {
  setDisplayPreferences, formatDate, formatTime, formatMoney, formatDuration,
  formatValue, formatNumber, dayKey,
} from './useFormatters'

// 23:30 UTC on 4 March is already 5 March in Karachi and still 4 March in New York.
const LATE = '2026-03-04T23:30:00Z'

describe('useFormatters', () => {
  beforeEach(() => {
    i18n.global.locale.value = 'en'
    setDisplayPreferences({ timeZone: 'UTC', dateFormat: '' })
  })

  describe('timezone', () => {
    it('renders the day and time in the org timezone, not the browser zone', () => {
      setDisplayPreferences({ timeZone: 'Asia/Karachi', dateFormat: 'YYYY-MM-DD' })
      expect(formatDate(LATE)).toBe('2026-03-05')
      expect(formatTime(LATE)).toBe('04:30 AM')
      expect(dayKey(LATE)).toBe('2026-03-05')

      setDisplayPreferences({ timeZone: 'America/New_York' })
      expect(formatDate(LATE)).toBe('2026-03-04')
      expect(dayKey(LATE)).toBe('2026-03-04')

      setDisplayPreferences({ dateFormat: 'DD/MM/YYYY' })
      expect(formatDate(LATE)).toBe('04/03/2026')
      setDisplayPreferences({ dateFormat: 'DD MMM YYYY' })
      expect(formatDate(LATE)).toBe('4 Mar 2026')
    })

    it('falls back to the browser zone when the zone is not a real one', () => {
      setDisplayPreferences({ timeZone: 'Mars/Olympus_Mons' })
      expect(formatDate(LATE)).not.toBe('')
    })

    it('returns empty for missing values and the raw string for unparseable ones', () => {
      expect(formatDate(null)).toBe('')
      expect(formatDate('not a date')).toBe('not a date')
    })
  })

  describe('locale switch', () => {
    it('follows the UI language on the next call', () => {
      expect(formatDate(LATE, 'dayMonth')).toBe('Mar 4')
      i18n.global.locale.value = 'es'
      expect(formatDate(LATE, 'dayMonth')).toBe('4 mar')
      expect(formatNumber(1234567)).toBe('1.234.567')
      i18n.global.locale.value = 'en'
      expect(formatNumber(1234567)).toBe('1,234,567')
    })
  })

  describe('formatMoney', () => {
    it('formats a valid currency', () => {
      expect(formatMoney(1500, 'USD')).toBe('$1,500')
      expect(formatMoney(1500, 'eur')).toBe('€1,500')
    })

    it('does not throw on an invalid currency code', () => {
      expect(() => formatMoney(1500, 'NOT-A-CODE')).not.toThrow()
      expect(formatMoney(1500, 'NOT-A-CODE')).toBe('1,500 NOT-A-CODE')
    })

    it('shows the plain number when there is no currency', () => {
      expect(formatMoney(1500, '')).toBe('1,500')
    })
  })

  describe('formatDuration', () => {
    it('reads as seconds, minutes and hours', () => {
      expect(formatDuration(0)).toBe('-')
      expect(formatDuration(45)).toBe('45s')
      expect(formatDuration(200)).toBe('3m 20s')
      expect(formatDuration(3900)).toBe('1h 5m')
    })
  })

  describe('formatValue', () => {
    it('renders stored values as text', () => {
      expect(formatValue(null)).toBe('—')
      expect(formatValue(true)).toBe('Yes')
      expect(formatValue(['a', 'b'])).toBe('a, b')
      expect(formatValue([{ text: 'Buy' }, { name: 'Help' }])).toBe('Buy, Help')
      expect(formatValue({ body: 'Hi' })).toBe('Hi')
      expect(formatValue({ a: 'x'.repeat(200) }, { maxLength: 10 })).toBe('{"a":"xxxx…')
    })
  })
})
