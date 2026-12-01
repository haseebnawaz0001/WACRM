import { type MaybeRefOrGetter, type Ref, ref, toValue, isRef, isReadonly, getCurrentInstance, onBeforeUnmount } from 'vue'
import { useRouter } from 'vue-router'

export interface UnsavedChangesGuardOptions {
  /**
   * Runs before the "leave without saving?" question. Return true to let the
   * navigation go ahead without asking — for example after saving a draft on
   * the way out. Errors count as false, so the question is still asked.
   */
  beforeLeave?: () => boolean | Promise<boolean>
}

/**
 * Asks before leaving an editor with unsaved changes (review FE-06, FE-07,
 * FED-07).
 *
 * - In-app navigation (sidebar, back button, links) is held and the
 *   UnsavedChangesDialog shown. "Leave" continues with `router.push`, so the
 *   router base path is respected and the app does not reload.
 * - Closing or reloading the tab triggers the browser's own prompt.
 * - Query-only changes on the same page (tabs, list state) are not held.
 *
 * Pair the returned refs with `<UnsavedChangesDialog>`.
 */
export function useUnsavedChangesGuard(
  hasChanges: MaybeRefOrGetter<boolean>,
  options: UnsavedChangesGuardOptions = {}
) {
  const router = useRouter()
  const showLeaveDialog = ref(false)
  let pendingRoute: string | null = null
  let bypass = false
  let removed = false

  const isDirty = () => toValue(hasChanges)

  const removeGuard = router.beforeEach(async (to, from) => {
    if (bypass || !isDirty() || to.path === from.path) return true
    if (options.beforeLeave) {
      let proceed = false
      try {
        proceed = await options.beforeLeave()
      } catch {
        proceed = false
      }
      if (proceed) return true
    }
    pendingRoute = to.fullPath
    showLeaveDialog.value = true
    return false
  })

  function onBeforeUnload(event: BeforeUnloadEvent) {
    if (!isDirty()) return
    event.preventDefault()
    // Older browsers need returnValue set to show the prompt.
    event.returnValue = ''
  }

  if (typeof window !== 'undefined') {
    window.addEventListener('beforeunload', onBeforeUnload)
  }

  function cleanup() {
    if (removed) return
    removed = true
    removeGuard()
    if (typeof window !== 'undefined') {
      window.removeEventListener('beforeunload', onBeforeUnload)
    }
  }

  if (getCurrentInstance()) onBeforeUnmount(cleanup)

  /** Leaves to the route that was held, discarding the changes. */
  async function confirmLeave() {
    const target = pendingRoute
    pendingRoute = null
    showLeaveDialog.value = false
    if (!target) return
    // The same view may stay mounted (e.g. /users/1 to /users/2), so the
    // discarded changes must not be counted against the next record.
    if (isRef(hasChanges) && !isReadonly(hasChanges)) (hasChanges as Ref<boolean>).value = false
    bypass = true
    try {
      // fullPath is relative to the router base, which router.push expects;
      // window.location would drop the base and 404 under a sub-path.
      await router.push(target)
    } finally {
      bypass = false
    }
  }

  function cancelLeave() {
    showLeaveDialog.value = false
    pendingRoute = null
  }

  /**
   * Runs a navigation that should not be held, such as moving to the new
   * record's URL right after saving it.
   */
  async function navigateWithoutGuard(to: Parameters<typeof router.push>[0]) {
    bypass = true
    try {
      return await router.push(to)
    } finally {
      bypass = false
    }
  }

  return { showLeaveDialog, confirmLeave, cancelLeave, navigateWithoutGuard, cleanup }
}
