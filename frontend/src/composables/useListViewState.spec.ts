// @vitest-environment happy-dom
import { describe, it, expect, vi, afterEach } from 'vitest'
import { defineComponent, h, nextTick } from 'vue'
import { mount, flushPromises, enableAutoUnmount } from '@vue/test-utils'
import { createRouter, createMemoryHistory } from 'vue-router'
import { useListViewState, useLatestRequest, type ListQuery, type ListResult } from './useListViewState'

type Row = { id: string }

function deferred<T>() {
  let resolve!: (v: T) => void
  let reject!: (e: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

async function setup(fetch: (q: ListQuery<unknown>, s: AbortSignal) => Promise<ListResult<Row>>, path = '/list') {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/list', component: { render: () => null } }]
  })
  await router.push(path)
  await router.isReady()
  let api!: ReturnType<typeof useListViewState<unknown, Row>>
  const Comp = defineComponent({
    setup() {
      api = useListViewState<unknown, Row>({ fetch, debounceMs: 50, pageSize: 10 })
      return () => h('div')
    }
  })
  const wrapper = mount(Comp, { global: { plugins: [router] } })
  return { api, router, wrapper }
}

enableAutoUnmount(afterEach)

afterEach(() => {
  vi.useRealTimers()
})

describe('useListViewState request sequencing', () => {
  it('keeps the newest response when an older one arrives last', async () => {
    const calls: Array<{ q: ListQuery<unknown>; signal: AbortSignal; d: ReturnType<typeof deferred<ListResult<Row>>> }> = []
    const fetch = (q: ListQuery<unknown>, signal: AbortSignal) => {
      const d = deferred<ListResult<Row>>()
      calls.push({ q, signal, d })
      return d.promise
    }
    const { api } = await setup(fetch)
    expect(calls).toHaveLength(1) // initial load on mount

    api.search.value = 'jo'
    api.applySearch()
    await nextTick()
    api.search.value = 'john'
    api.applySearch()
    await nextTick()
    expect(calls.map(c => c.q.search)).toEqual(['', 'jo', 'john'])
    // Older loads were aborted when newer ones started.
    expect(calls[0].signal.aborted).toBe(true)
    expect(calls[1].signal.aborted).toBe(true)

    calls[2].d.resolve({ items: [{ id: 'john' }], total: 1 })
    await flushPromises()
    calls[1].d.resolve({ items: [{ id: 'jo' }], total: 5 })
    calls[0].d.resolve({ items: [{ id: 'all' }], total: 9 })
    await flushPromises()

    expect(api.items.value).toEqual([{ id: 'john' }])
    expect(api.total.value).toBe(1)
    expect(api.isLoading.value).toBe(false)
  })

  it('ignores a superseded failure', async () => {
    const calls: Array<ReturnType<typeof deferred<ListResult<Row>>>> = []
    const { api } = await setup(() => {
      const d = deferred<ListResult<Row>>()
      calls.push(d)
      return d.promise
    })
    api.setPage(2)
    await nextTick()
    calls[1].resolve({ items: [{ id: 'p2' }], total: 20 })
    calls[0].reject(new Error('slow and failed'))
    await flushPromises()
    expect(api.error.value).toBe(false)
    expect(api.items.value).toEqual([{ id: 'p2' }])
  })

  it('debounces the search and resets to page 1 with one load', async () => {
    vi.useFakeTimers()
    const fetch = vi.fn(async (q: ListQuery<unknown>) => ({ items: [{ id: `${q.search}:${q.page}` }], total: 1 }))
    const { api, router } = await setup(fetch, '/list?page=3')
    expect(api.page.value).toBe(3)
    expect(fetch).toHaveBeenCalledTimes(1)

    api.search.value = 'j'
    api.search.value = 'jo'
    api.search.value = 'joh'
    await nextTick()
    expect(fetch).toHaveBeenCalledTimes(1)
    vi.advanceTimersByTime(60)
    await nextTick()
    await nextTick()
    await vi.runAllTimersAsync()
    await flushPromises()

    expect(fetch).toHaveBeenCalledTimes(2)
    expect(fetch.mock.calls[1][0]).toMatchObject({ search: 'joh', page: 1, limit: 10, offset: 0 })
    expect(router.currentRoute.value.query).toEqual({ q: 'joh' })
  })
})

describe('useLatestRequest', () => {
  it('returns null for superseded calls', async () => {
    const { run } = useLatestRequest()
    const a = deferred<string>()
    const b = deferred<string>()
    const first = run(() => a.promise)
    const second = run(() => b.promise)
    b.resolve('b')
    a.resolve('a')
    expect(await second).toBe('b')
    expect(await first).toBeNull()
  })
})
