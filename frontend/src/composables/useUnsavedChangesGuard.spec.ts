// @vitest-environment happy-dom
import { describe, it, expect, afterEach } from 'vitest'
import { defineComponent, h, ref } from 'vue'
import { mount, flushPromises, enableAutoUnmount } from '@vue/test-utils'
import { createRouter, createMemoryHistory } from 'vue-router'
import { useUnsavedChangesGuard } from './useUnsavedChangesGuard'

async function setup(options: Parameters<typeof useUnsavedChangesGuard>[1] = {}) {
  const router = createRouter({
    history: createMemoryHistory('/sub/'),
    routes: [
      { path: '/edit/:id', component: { render: () => null } },
      { path: '/other', component: { render: () => null } }
    ]
  })
  await router.push('/edit/1')
  await router.isReady()
  const dirty = ref(false)
  let guard!: ReturnType<typeof useUnsavedChangesGuard>
  const Comp = defineComponent({
    setup() {
      guard = useUnsavedChangesGuard(dirty, options)
      return () => h('div')
    }
  })
  const wrapper = mount(Comp, { global: { plugins: [router] } })
  return { router, dirty, guard, wrapper }
}

// Each test's editor must be gone before the next, or its beforeunload
// listener answers for it.
enableAutoUnmount(afterEach)

describe('useUnsavedChangesGuard', () => {
  it('lets navigation through when nothing changed', async () => {
    const { router } = await setup()
    await router.push('/other')
    expect(router.currentRoute.value.path).toBe('/other')
  })

  it('holds navigation, then continues with router.push on Leave', async () => {
    const { router, dirty, guard } = await setup()
    dirty.value = true
    await router.push('/other?tab=2')
    expect(router.currentRoute.value.path).toBe('/edit/1')
    expect(guard.showLeaveDialog.value).toBe(true)

    await guard.confirmLeave()
    await flushPromises()
    // The router (and its base) did the navigation: no full page load.
    expect(router.currentRoute.value.fullPath).toBe('/other?tab=2')
    expect(guard.showLeaveDialog.value).toBe(false)
    expect(dirty.value).toBe(false)
  })

  it('stays on Stay', async () => {
    const { router, dirty, guard } = await setup()
    dirty.value = true
    await router.push('/other')
    guard.cancelLeave()
    expect(guard.showLeaveDialog.value).toBe(false)
    expect(router.currentRoute.value.path).toBe('/edit/1')
  })

  it('does not hold query-only changes on the same page', async () => {
    const { router, dirty, guard } = await setup()
    dirty.value = true
    await router.push('/edit/1?tab=fields')
    expect(router.currentRoute.value.fullPath).toBe('/edit/1?tab=fields')
    expect(guard.showLeaveDialog.value).toBe(false)
  })

  it('lets beforeLeave allow the navigation without asking', async () => {
    let saved = false
    const { router, dirty, guard } = await setup({
      beforeLeave: async () => {
        saved = true
        return true
      }
    })
    dirty.value = true
    await router.push('/other')
    expect(saved).toBe(true)
    expect(guard.showLeaveDialog.value).toBe(false)
    expect(router.currentRoute.value.path).toBe('/other')
  })

  it('asks the browser before closing the tab only while dirty', async () => {
    const { dirty, wrapper } = await setup()
    const clean = new Event('beforeunload', { cancelable: true })
    window.dispatchEvent(clean)
    expect(clean.defaultPrevented).toBe(false)

    dirty.value = true
    const unsaved = new Event('beforeunload', { cancelable: true })
    window.dispatchEvent(unsaved)
    expect(unsaved.defaultPrevented).toBe(true)

    wrapper.unmount()
    const afterUnmount = new Event('beforeunload', { cancelable: true })
    window.dispatchEvent(afterUnmount)
    expect(afterUnmount.defaultPrevented).toBe(false)
  })

  it('removes its router guard on unmount', async () => {
    const { router, dirty, wrapper } = await setup()
    dirty.value = true
    wrapper.unmount()
    await router.push('/other')
    expect(router.currentRoute.value.path).toBe('/other')
  })
})
