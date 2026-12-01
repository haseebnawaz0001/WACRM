/**
 * The one list composable: state in the URL, a debounced search, and requests
 * that cannot overwrite each other (plan 10, S12; review FED-01, FE-03).
 *
 * Every list page kept its filters, sort and page in local refs. That made a
 * list un-shareable — "the overdue ones assigned to Sam" could only be
 * described in words — and lost the view on every reload, which is the moment
 * someone most wants it back. Keeping the state in the URL fixes both, and
 * costs nothing at the call site.
 *
 * The URL is the single source: the composable writes to it and reads back
 * from it, so the browser's back button moves through views the way a person
 * expects rather than leaving the address bar disagreeing with the screen.
 *
 * Given a `fetch` function it also loads the list. Each load aborts the one
 * before it and only the latest response is written, so typing "john" quickly
 * can never end with the slower results for "jo" on screen.
 */
import { computed, getCurrentInstance, onBeforeUnmount, onMounted, ref, shallowRef, watch, type Ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'

export interface ListViewState<F> {
  view: string
  search: string
  sortKey: string
  sortDir: 'asc' | 'desc'
  page: number
  filter: F | null
}

/** What a `fetch` function receives: the list state plus paging helpers. */
export interface ListQuery<F> extends ListViewState<F> {
  /** Page size. */
  limit: number
  /** Zero-based offset of the first row on this page. */
  offset: number
}

export interface ListResult<T> {
  items: T[]
  total: number
}

type Trigger = 'view' | 'search' | 'sort' | 'page' | 'filter'

export interface ListViewOptions<F, T = unknown> {
  /** Named tab — "mine", "all", "overdue". */
  defaultView?: string
  defaultSortKey?: string
  defaultSortDir?: 'asc' | 'desc'
  /**
   * Query parameter prefix, so two lists on one page do not fight over
   * `?page=`.
   */
  prefix?: string
  /** Parse the filter from its URL form. Invalid input must return null. */
  parseFilter?: (raw: string) => F | null
  /** Serialise the filter for the URL. */
  serialiseFilter?: (filter: F) => string
  /** Delay between the last keystroke and the search being applied. */
  debounceMs?: number
  /** Rows per page, passed to `fetch` as `limit`. */
  pageSize?: number
  /**
   * Loads one page. The signal is aborted when a newer load starts or the
   * component unmounts; responses from superseded loads are ignored either
   * way, so passing it on is an optimisation, not a requirement.
   */
  fetch?: (query: ListQuery<F>, signal: AbortSignal) => Promise<ListResult<T>>
  /** Called with the error when the latest load fails (not when aborted). */
  onError?: (error: unknown) => void
  /** Load on mount. Default true when `fetch` is given. */
  immediate?: boolean
  /**
   * Which state changes reload the list. Default: all of them. A page whose
   * filter is applied with an explicit button leaves 'filter' out and calls
   * `reload()` itself.
   */
  reloadOn?: Trigger[]
}

const STATE_KEYS = ['view', 'q', 'sort', 'dir', 'page', 'filter'] as const

export function useListViewState<F = unknown, T = unknown>(options: ListViewOptions<F, T> = {}) {
  const {
    defaultView = '',
    defaultSortKey = '',
    defaultSortDir = 'desc',
    prefix = '',
    parseFilter,
    serialiseFilter,
    debounceMs = 300,
    pageSize = 20,
    fetch,
    onError,
    immediate = true,
    reloadOn = ['view', 'search', 'sort', 'page', 'filter']
  } = options

  const route = useRoute()
  const router = useRouter()

  const key = (name: string) => (prefix ? `${prefix}_${name}` : name)

  function readString(name: string, fallback: string): string {
    const raw = route.query[key(name)]
    return typeof raw === 'string' && raw !== '' ? raw : fallback
  }

  function readFilter(): F | null {
    if (!parseFilter) return null
    const raw = readString('filter', '')
    // A malformed filter in a pasted URL shows the unfiltered list rather than
    // an error: the person wanted to see something, and a broken query
    // parameter is not their problem to debug.
    return raw ? parseFilter(raw) : null
  }

  const view = ref(readString('view', defaultView))
  /** What the search box shows. Bind this with v-model. */
  const search = ref(readString('q', ''))
  /** The search the list is actually filtered by, `debounceMs` behind `search`. */
  const appliedSearch = ref(search.value)
  const sortKey = ref(readString('sort', defaultSortKey))
  const sortDir = ref<'asc' | 'desc'>(
    readString('dir', defaultSortDir) === 'asc' ? 'asc' : 'desc'
  )
  const page = ref(Math.max(1, Number(readString('page', '1')) || 1))
  const filter = ref<F | null>(readFilter()) as Ref<F | null>

  /** Everything a caller needs to build a request. */
  const state = computed<ListViewState<F>>(() => ({
    view: view.value,
    search: appliedSearch.value,
    sortKey: sortKey.value,
    sortDir: sortDir.value,
    page: page.value,
    filter: filter.value as F | null
  }))

  // --- Search debounce ---

  let searchTimer: ReturnType<typeof setTimeout> | undefined
  watch(search, (value) => {
    clearTimeout(searchTimer)
    if (value === appliedSearch.value) return
    searchTimer = setTimeout(() => {
      appliedSearch.value = search.value
    }, debounceMs)
  })

  /** Applies the typed search now, e.g. when Enter is pressed. */
  function applySearch() {
    clearTimeout(searchTimer)
    appliedSearch.value = search.value
  }

  // --- URL sync ---

  let writes = 0

  function syncToUrl() {
    const query: Record<string, string> = {}
    // Only non-default values go in, so a URL says what is unusual about this
    // view rather than restating every default.
    for (const [name, value, fallback] of [
      ['view', view.value, defaultView],
      ['q', appliedSearch.value, ''],
      ['sort', sortKey.value, defaultSortKey],
      ['dir', sortDir.value, defaultSortDir],
      ['page', String(page.value), '1']
    ] as const) {
      if (value && value !== fallback) query[key(name)] = value
    }
    if (filter.value && serialiseFilter) {
      const raw = serialiseFilter(filter.value as F)
      if (raw) query[key('filter')] = raw
    }

    // Keep any query parameters that belong to somebody else on this page.
    const ours = new Set<string>(STATE_KEYS.map(key))
    const preserved: Record<string, any> = {}
    for (const [name, value] of Object.entries(route.query)) {
      if (!ours.has(name)) preserved[name] = value
    }

    const next = { ...preserved, ...query }
    if (sameQuery(next, route.query)) return

    writes++
    // replace, not push: changing a filter is refining one view, not
    // navigating, and pushing would make Back walk through every keystroke.
    void router
      .replace({ query: next })
      .catch(() => {})
      .finally(() => {
        writes--
      })
  }

  // Follow the URL when it changes underneath us: the back button, a pasted
  // link, or a nav item pointing at a preset view.
  watch(
    () => route.query,
    () => {
      if (writes > 0) return
      view.value = readString('view', defaultView)
      const q = readString('q', '')
      if (q !== appliedSearch.value) {
        clearTimeout(searchTimer)
        search.value = q
        appliedSearch.value = q
      }
      sortKey.value = readString('sort', defaultSortKey)
      sortDir.value = readString('dir', defaultSortDir) === 'asc' ? 'asc' : 'desc'
      page.value = Math.max(1, Number(readString('page', '1')) || 1)
      if (parseFilter) {
        const parsed = readFilter()
        if (JSON.stringify(parsed) !== JSON.stringify(filter.value)) filter.value = parsed
      }
    }
  )

  // --- Loading ---

  const items = ref([]) as Ref<T[]>
  const total = ref(0)
  const isLoading = ref(false)
  const error = ref(false)
  const lastError = shallowRef<unknown>(null)

  let latest = 0
  let controller: AbortController | null = null
  let alive = true

  /**
   * Loads the current page. Safe to call at any time: a newer call aborts
   * this one, and only the newest response is written.
   */
  async function reload(): Promise<void> {
    if (!fetch) return
    const id = ++latest
    controller?.abort()
    const own = new AbortController()
    controller = own
    isLoading.value = true
    error.value = false
    const s = state.value
    try {
      const result = await fetch(
        { ...s, limit: pageSize, offset: (s.page - 1) * pageSize },
        own.signal
      )
      if (id !== latest || !alive) return
      items.value = result.items ?? []
      total.value = result.total ?? 0
    } catch (e) {
      if (id !== latest || !alive || own.signal.aborted) return
      error.value = true
      lastError.value = e
      onError?.(e)
    } finally {
      if (id === latest && alive) {
        isLoading.value = false
        controller = null
      }
    }
  }

  /** True while `id` is the newest load. Exposed for tests and callers. */
  const isCurrent = (id: number) => id === latest

  // One watcher for everything, so a change that also resets the page fires
  // one load, not two.
  const filterKey = computed(() => JSON.stringify(filter.value ?? null))
  // What caused a page reset, so the reset itself is judged by that cause:
  // editing a filter that only applies on "Apply" must not reload just
  // because it also sent the list back to page 1.
  let resetCause: Trigger[] | null = null
  watch(
    [view, appliedSearch, filterKey, sortKey, sortDir, page],
    ([v, q, f, sk, sd, p], [pv, pq, pf, psk, psd, pp]) => {
      syncToUrl()
      const changed: Trigger[] = []
      if (v !== pv) changed.push('view')
      if (q !== pq) changed.push('search')
      if (f !== pf) changed.push('filter')
      if (sk !== psk || sd !== psd) changed.push('sort')
      if (p !== pp) changed.push('page')
      // Changing the view, the search or the filter means a different list,
      // so the page number from the old one is meaningless — and "no results"
      // on page 4 is the most confusing way to show it.
      const listChanged = v !== pv || q !== pq || f !== pf
      if (listChanged && p !== 1) {
        resetCause = changed
        page.value = 1
        return
      }
      const causes = resetCause && changed.length === 1 && changed[0] === 'page' ? resetCause : changed
      resetCause = null
      if (!fetch) return
      if (causes.some(c => reloadOn.includes(c))) void reload()
    }
  )

  function setPage(next: number) {
    page.value = Math.max(1, next)
  }

  function reset() {
    view.value = defaultView
    search.value = ''
    applySearch()
    sortKey.value = defaultSortKey
    sortDir.value = defaultSortDir
    page.value = 1
    filter.value = null
  }

  if (getCurrentInstance()) {
    if (fetch && immediate) onMounted(() => void reload())
    onBeforeUnmount(() => {
      alive = false
      clearTimeout(searchTimer)
      controller?.abort()
    })
  }

  return {
    view,
    search,
    appliedSearch,
    applySearch,
    sortKey,
    sortDir,
    page,
    setPage,
    filter,
    state,
    reset,
    pageSize,
    items,
    total,
    isLoading,
    error,
    lastError,
    reload,
    isCurrent
  }
}

function sameQuery(a: Record<string, any>, b: Record<string, any>): boolean {
  const ka = Object.keys(a)
  const kb = Object.keys(b)
  if (ka.length !== kb.length) return false
  return ka.every(k => String(a[k]) === String(b[k]))
}

/**
 * Sequencing for one-off searches that are not URL-backed lists, such as a
 * picker's results: `run` returns null for any response that a newer call has
 * superseded, so callers simply ignore null.
 */
export function useLatestRequest() {
  let latest = 0
  let controller: AbortController | null = null

  async function run<R>(fn: (signal: AbortSignal) => Promise<R>): Promise<R | null> {
    const id = ++latest
    controller?.abort()
    const own = new AbortController()
    controller = own
    try {
      const result = await fn(own.signal)
      return id === latest ? result : null
    } catch (e) {
      if (id !== latest || own.signal.aborted) return null
      throw e
    }
  }

  function cancel() {
    latest++
    controller?.abort()
    controller = null
  }

  if (getCurrentInstance()) onBeforeUnmount(cancel)

  return { run, cancel }
}

/** Filter serialisation for callers whose filter is a plain object. */
export function jsonFilterCodec<F>() {
  return {
    parseFilter: (raw: string): F | null => {
      try {
        return JSON.parse(decodeURIComponent(raw)) as F
      } catch {
        return null
      }
    },
    serialiseFilter: (filter: F): string => {
      try {
        return encodeURIComponent(JSON.stringify(filter))
      } catch {
        return ''
      }
    }
  }
}
