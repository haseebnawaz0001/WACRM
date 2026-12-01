import { type ClassValue, clsx } from 'clsx'
import { twMerge } from 'tailwind-merge'

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}

export function truncate(str: string, length: number): string {
  if (str.length <= length) return str
  return str.slice(0, length) + '...'
}

export function debounce<T extends (...args: any[]) => any>(
  fn: T,
  delay: number
): (...args: Parameters<T>) => void {
  let timeoutId: ReturnType<typeof setTimeout>
  return (...args: Parameters<T>) => {
    clearTimeout(timeoutId)
    timeoutId = setTimeout(() => fn(...args), delay)
  }
}

export function generateId(): string {
  return Math.random().toString(36).substring(2, 15)
}

export function getInitials(name: string): string {
  return name
    .split(' ')
    .map(n => n[0])
    .join('')
    .toUpperCase()
    .slice(0, 2)
}

/**
 * The colours an avatar can take.
 *
 * Flat, not gradients. A two-stop gradient on a 36px circle is decoration at a
 * size too small to read as one — it shows up as a slightly dirty colour and
 * makes twenty avatars in a list look like a smudge rather than a set.
 *
 * Every entry is deep enough that white initials clear 4.5:1 against it, which
 * rules out the yellow-to-green part of the wheel at this lightness; the ten
 * hues left are spaced far enough apart that two rows next to each other are
 * always told apart. Light mode uses the same colours: they are already dark,
 * and lightening them would drop the initials below readable.
 */
const avatarColors = [
  'bg-[#2563eb]', // blue
  'bg-[#4f46e5]', // indigo
  'bg-[#7c3aed]', // violet
  'bg-[#9333ea]', // purple
  'bg-[#c026d3]', // fuchsia
  'bg-[#db2777]', // pink
  'bg-[#e11d48]', // rose
  'bg-[#dc2626]', // red
  'bg-[#0e7490]', // cyan
  'bg-[#0f766e]'  // teal
]

/**
 * Picks a stable colour for a name.
 *
 * The same person keeps the same colour everywhere they appear — the list, the
 * thread header, a note, a deal card — because the colour is doing the work of
 * recognition before the name is read.
 */
export function getAvatarColor(name: string): string {
  if (!name) return avatarColors[0]
  let hash = 0
  for (let i = 0; i < name.length; i++) {
    hash = name.charCodeAt(i) + ((hash << 5) - hash)
  }
  return avatarColors[Math.abs(hash) % avatarColors.length]
}

export function formatLabel(key: string): string {
  return key
    // A dot separates a namespaced key the same way an underscore separates
    // words, and it reached the audit log's resource column unhandled: rows
    // read "Settings.Notification" where every neighbour read like English.
    .replace(/[._]/g, ' ')
    .replace(/([a-z])([A-Z])/g, '$1 $2')
    .replace(/\b\w/g, c => c.toUpperCase())
}

export function getQualityBadgeClass(rating: string): string {
  if (!rating) return 'bg-gray-800 text-gray-400 light:bg-gray-100 light:text-gray-600'
  switch (rating.toUpperCase()) {
    case 'GREEN':
    case 'HIGH':
      return 'bg-green-950 text-green-400 border border-green-800/40 light:bg-green-100 light:text-green-800'
    case 'YELLOW':
    case 'MEDIUM':
      return 'bg-yellow-950 text-yellow-400 border border-yellow-800/40 light:bg-yellow-100 light:text-yellow-800'
    case 'RED':
    case 'LOW':
      return 'bg-red-950 text-red-400 border border-red-800/40 light:bg-red-100 light:text-red-800'
    default:
      return 'bg-gray-800 text-gray-400 light:bg-gray-100 light:text-gray-600'
  }
}

export function getQualityRatingLabel(rating: string | undefined, t: (key: string) => string): string {
  switch ((rating || '').toUpperCase()) {
    case '':
    case 'UNKNOWN':
      return t('accounts.qualityUnknown')
    case 'GREEN':
    case 'HIGH':
      return t('accounts.qualityGreen')
    case 'YELLOW':
    case 'MEDIUM':
      return t('accounts.qualityYellow')
    case 'RED':
    case 'LOW':
      return t('accounts.qualityRed')
    default:
      return rating || ''
  }
}

export function getVerificationBadgeClass(status: string): string {
  if (!status) return 'bg-gray-800 text-gray-400 light:bg-gray-100 light:text-gray-600'
  switch (status.toUpperCase()) {
    case 'VERIFIED':
    case 'VERIFIED_CODE':
      return 'bg-green-950 text-green-400 border border-green-800/40 light:bg-green-100 light:text-green-800'
    case 'NOT_VERIFIED':
      return 'bg-red-950 text-red-400 border border-red-800/40 light:bg-red-100 light:text-red-800'
    case 'EXPIRED':
      return 'bg-amber-950 text-amber-400 border border-amber-800/40 light:bg-amber-100 light:text-amber-800'
    default:
      return 'bg-gray-800 text-gray-400 light:bg-gray-100 light:text-gray-600'
  }
}

export function getVerificationStatusLabel(status: string | undefined, t: (key: string) => string): string {
  switch ((status || '').toUpperCase()) {
    case 'VERIFIED':
    case 'VERIFIED_CODE':
      return t('accounts.statusVerified')
    case 'NOT_VERIFIED':
      return t('accounts.statusNotVerified')
    case 'EXPIRED':
      return t('accounts.statusExpired')
    default:
      return status || ''
  }
}

export function formatLimitTier(
  tier: string | undefined,
  isSandbox: boolean | undefined,
  t: (key: string) => string
): string {
  if (isSandbox) {
    return t('accounts.limitTierSandbox')
  }
  if (!tier) {
    return t('accounts.limitTierDefault')
  }
  const clean = tier.toUpperCase().replace('TIER_', '')
  switch (clean) {
    case '250':
      return t('accounts.limitTier250')
    case '2K':
      return t('accounts.limitTier2K')
    case '10K':
      return t('accounts.limitTier10K')
    case '100K':
      return t('accounts.limitTier100K')
    case 'UNLIMITED':
      return t('accounts.limitTierUnlimited')
    default:
      return `${clean} msgs/day`
  }
}

