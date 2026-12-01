/**
 * Keeps other open tabs in step with an org switch or logout (review FE-10).
 *
 * Switching org rotates the shared session cookie and the stored org id, so a
 * tab left open on the old org would show org A's records while its requests
 * now act on org B. Reloading those tabs makes them load the new org cleanly.
 * The `storage` event only fires in the *other* tabs, never the one that made
 * the change.
 */
export const ORG_KEY = 'selected_organization_id'
export const USER_KEY = 'user'

export function shouldReloadForStorageChange(e: Pick<StorageEvent, 'key' | 'oldValue' | 'newValue'>): boolean {
  // localStorage.clear() in another tab.
  if (e.key === null) return true
  if (e.key === ORG_KEY) return e.oldValue !== e.newValue
  // Logged out in another tab: this one's session is gone too.
  if (e.key === USER_KEY) return e.oldValue !== null && e.newValue === null
  return false
}

export function watchOtherTabs(reload: () => void = () => window.location.reload()): () => void {
  const onStorage = (e: StorageEvent) => {
    if (e.storageArea && e.storageArea !== window.localStorage) return
    if (shouldReloadForStorageChange(e)) reload()
  }
  window.addEventListener('storage', onStorage)
  return () => window.removeEventListener('storage', onStorage)
}
