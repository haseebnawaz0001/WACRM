import { computed, reactive } from 'vue'
import { i18n } from '@/i18n'

/**
 * The one place the product turns dates, money, durations and raw values into
 * words (FED-02, FED-03).
 *
 * The zone is the user's own override if they set one, then the organization's,
 * then the browser's; the auth store pushes it in through
 * `setDisplayPreferences`. The locale is the UI language, read from the global
 * i18n instance on every call, so a template that calls `formatDate()` re-renders
 * when the language changes — there is no module copy of the locale to go stale.
 *
 * The functions are plain module exports so stores, services and helpers
 * outside a component can use them too; `useFormatters()` returns the same
 * functions for components that prefer the composable form.
 */

/** Date format presets, matching what the settings page offers. */
export const DATE_STYLES: Record<string, Intl.DateTimeFormatOptions> = {
  'DD/MM/YYYY': { day: '2-digit', month: '2-digit', year: 'numeric' },
  'MM/DD/YYYY': { month: '2-digit', day: '2-digit', year: 'numeric' },
  'YYYY-MM-DD': { year: 'numeric', month: '2-digit', day: '2-digit' },
  'DD MMM YYYY': { day: 'numeric', month: 'short', year: 'numeric' },
}

const DEFAULT_DATE_STYLE: Intl.DateTimeFormatOptions = {
  year: 'numeric',
  month: 'short',
  day: 'numeric',
}

/** Named shapes the screens use, so call sites say what they mean. */
export const DATE_PRESETS = {
  /** "Mar 4" */
  dayMonth: { month: 'short', day: 'numeric' },
  /** "Mar 2026" */
  monthYear: { month: 'short', year: 'numeric' },
  /** "Tue" */
  weekday: { weekday: 'short' },
  /** "Tuesday, March 4, 2026" */
  long: { weekday: 'long', month: 'long', day: 'numeric', year: 'numeric' },
  /** "Tue 14:05" */
  weekdayTime: { weekday: 'short', hour: 'numeric', minute: '2-digit' },
} satisfies Record<string, Intl.DateTimeFormatOptions>

export type DatePreset = keyof typeof DATE_PRESETS
type DateInput = string | number | Date | null | undefined

const prefs = reactive<{ timeZone: string | undefined; dateFormat: string }>({
  timeZone: undefined,
  dateFormat: '',
})

/** setDisplayPreferences is called by the auth store when the user or org changes. */
export function setDisplayPreferences(next: { timeZone?: string; dateFormat?: string }) {
  if (next.timeZone !== undefined) prefs.timeZone = next.timeZone || undefined
  if (next.dateFormat !== undefined) prefs.dateFormat = next.dateFormat
}

function currentLocale(): string {
  const l = i18n.global.locale as unknown as { value: string } | string
  return typeof l === 'string' ? l : l.value
}

function toDate(value: DateInput): Date | null {
  if (value === null || value === undefined || value === '') return null
  const d = value instanceof Date ? value : new Date(value)
  return Number.isNaN(d.getTime()) ? null : d
}

function resolveOptions(options?: Intl.DateTimeFormatOptions | DatePreset) {
  return typeof options === 'string' ? DATE_PRESETS[options] : options
}

/** format renders a date with raw Intl options in the display zone and language. */
export function format(value: DateInput, options?: Intl.DateTimeFormatOptions | DatePreset): string {
  const d = toDate(value)
  if (!d) return typeof value === 'string' ? value : ''
  const opts = resolveOptions(options) || {}
  const locale = currentLocale()
  try {
    return new Intl.DateTimeFormat(locale, { timeZone: prefs.timeZone, ...opts }).format(d)
  } catch {
    // An unknown IANA zone must not blank out a screen; fall back to the
    // browser's zone.
    return new Intl.DateTimeFormat(locale, opts).format(d)
  }
}

/** formatDate uses the org's date format unless a preset or options are given. */
export function formatDate(value: DateInput, options?: Intl.DateTimeFormatOptions | DatePreset): string {
  if (typeof options === 'string') return format(value, options)
  const style = DATE_STYLES[prefs.dateFormat]
  if (style && !options) {
    const d = toDate(value)
    if (!d) return typeof value === 'string' ? value : ''
    return orderedDate(d, prefs.dateFormat, style)
  }
  return format(value, { ...(style || DEFAULT_DATE_STYLE), ...options })
}

/**
 * orderedDate lays the parts out in the order the org chose. Intl ignores the
 * key order of its options, so `{ year, month, day }` still renders as
 * "03/05/2026" in English; the preset only picks the parts, and the pattern
 * picks where they go. Month names still come from the UI language.
 */
function orderedDate(d: Date, pattern: string, style: Intl.DateTimeFormatOptions): string {
  const locale = currentLocale()
  let parts: Intl.DateTimeFormatPart[]
  try {
    parts = new Intl.DateTimeFormat(locale, { timeZone: prefs.timeZone, ...style }).formatToParts(d)
  } catch {
    parts = new Intl.DateTimeFormat(locale, style).formatToParts(d)
  }
  const get = (type: string) => parts.find(p => p.type === type)?.value ?? ''
  return pattern
    .replace('YYYY', get('year'))
    .replace(/MMM|MM/, get('month'))
    .replace('DD', get('day'))
}

export function formatTime(value: DateInput): string {
  if (!toDate(value)) return ''
  return format(value, { hour: '2-digit', minute: '2-digit' })
}

export function formatDateTime(value: DateInput): string {
  if (!toDate(value)) return typeof value === 'string' ? value : ''
  return `${formatDate(value)} ${formatTime(value)}`
}

/**
 * dayKey is the calendar day ("2026-03-04") a moment falls on in the display
 * zone. Use it to compare or group by day: comparing `toDateString()` uses the
 * browser's zone and splits the org's day at the wrong midnight.
 */
export function dayKey(value: DateInput): string {
  const d = toDate(value)
  if (!d) return ''
  const opts: Intl.DateTimeFormatOptions = { year: 'numeric', month: '2-digit', day: '2-digit' }
  let parts: Intl.DateTimeFormatPart[]
  try {
    parts = new Intl.DateTimeFormat('en-CA', { timeZone: prefs.timeZone, ...opts }).formatToParts(d)
  } catch {
    parts = new Intl.DateTimeFormat('en-CA', opts).formatToParts(d)
  }
  const get = (type: string) => parts.find(p => p.type === type)?.value ?? ''
  return `${get('year')}-${get('month')}-${get('day')}`
}

/**
 * formatRelative reads as "3 minutes ago" up to a week, then as a date.
 * Beyond a week "412 days ago" is arithmetic, not information.
 */
export function formatRelative(value: DateInput): string {
  const d = toDate(value)
  if (!d) return ''

  const seconds = Math.round((d.getTime() - Date.now()) / 1000)
  if (Math.abs(seconds) > 7 * 24 * 60 * 60) return formatDate(d)

  const units: Array<[Intl.RelativeTimeFormatUnit, number]> = [
    ['second', 60],
    ['minute', 60],
    ['hour', 24],
    ['day', 7],
  ]
  let n = seconds
  for (const [unit, step] of units) {
    if (Math.abs(n) < step) {
      return new Intl.RelativeTimeFormat(currentLocale(), { numeric: 'auto' }).format(Math.round(n), unit)
    }
    n /= step
  }
  return formatDate(d)
}

/** formatNumber groups digits the way the UI language does. */
export function formatNumber(value: number | null | undefined, options?: Intl.NumberFormatOptions): string {
  if (value === null || value === undefined || Number.isNaN(value)) return ''
  return new Intl.NumberFormat(currentLocale(), options).format(value)
}

/**
 * formatMoney never throws. `Intl.NumberFormat` throws on an unknown currency
 * code, and one bad value must not take a whole board down (FE-11), so a bad
 * or missing code falls back to the plain number with the code after it.
 */
export function formatMoney(
  value: number | null | undefined,
  currency?: string | null,
  options?: Intl.NumberFormatOptions,
): string {
  const amount = Number(value ?? 0)
  const code = (currency || '').trim().toUpperCase()
  if (code) {
    try {
      return new Intl.NumberFormat(currentLocale(), {
        style: 'currency',
        currency: code,
        maximumFractionDigits: 0,
        ...options,
      }).format(amount)
    } catch {
      // fall through to the plain form
    }
  }
  const plain = formatNumber(amount, { maximumFractionDigits: 0, ...options, style: 'decimal', currency: undefined })
  return code ? `${plain} ${code}` : plain
}

function unit(n: number, u: 'hour' | 'minute' | 'second'): string {
  return new Intl.NumberFormat(currentLocale(), { style: 'unit', unit: u, unitDisplay: 'narrow' }).format(n)
}

/**
 * formatDuration turns seconds into "45s", "3m 20s", "1h 5m". Zero or missing
 * is `empty` ("-" by default): a call that never connected did not last zero
 * seconds.
 */
export function formatDuration(seconds: number | null | undefined, empty = '-'): string {
  if (!seconds || seconds < 0) return empty
  const total = Math.round(seconds)
  if (total < 60) return unit(total, 'second')
  const mins = Math.floor(total / 60)
  const secs = total % 60
  if (mins < 60) return secs ? `${unit(mins, 'minute')} ${unit(secs, 'second')}` : unit(mins, 'minute')
  const hours = Math.floor(mins / 60)
  const rest = mins % 60
  return rest ? `${unit(hours, 'hour')} ${unit(rest, 'minute')}` : unit(hours, 'hour')
}

/**
 * formatValue renders a stored field value (an audit change, a metadata cell)
 * as text: lists joined, booleans as Yes/No, objects as their `body` or JSON.
 * `maxLength` trims long JSON so one value can't stretch a panel.
 */
export function formatValue(val: unknown, opts: { empty?: string; maxLength?: number } = {}): string {
  const empty = opts.empty ?? '—'
  if (val === null || val === undefined || val === '') return empty
  if (typeof val === 'boolean') return i18n.global.t(val ? 'common.yes' : 'common.no')
  if (Array.isArray(val)) {
    if (val.length === 0) return empty
    if (typeof val[0] === 'object' && val[0] !== null) {
      return val
        .map((item: any) => item.text || item.name || item.title || JSON.stringify(item))
        .join(', ')
    }
    return val.join(', ') || empty
  }
  if (typeof val === 'object') {
    const body = (val as { body?: unknown }).body
    if (body) return String(body)
    const s = JSON.stringify(val)
    return opts.maxLength && s.length > opts.maxLength ? s.slice(0, opts.maxLength) + '…' : s
  }
  return String(val)
}

const formatters = {
  format,
  formatDate,
  formatTime,
  formatDateTime,
  formatRelative,
  formatNumber,
  formatMoney,
  formatDuration,
  formatValue,
  dayKey,
}

export function useFormatters() {
  const timeZone = computed(() => prefs.timeZone)
  return { timeZone, ...formatters }
}
