// @vitest-environment happy-dom
import { describe, it, expect, vi, beforeEach } from 'vitest'
import axios, { AxiosError, type AxiosAdapter, type InternalAxiosRequestConfig } from 'axios'

const clearAuth = vi.fn()
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ clearAuth }) }))

const { api, authService, skipsTokenRefresh } = await import('./api')

function respond(config: InternalAxiosRequestConfig, status: number, data: unknown = {}) {
  const response = { data, status, statusText: String(status), headers: {}, config }
  if (status >= 400) {
    return Promise.reject(new AxiosError('failed', String(status), config, null, response as any))
  }
  return Promise.resolve(response)
}

describe('skipsTokenRefresh', () => {
  it('skips only the endpoints that create, renew or end a session', () => {
    for (const url of ['/auth/login', '/auth/refresh', '/auth/register', '/auth/logout']) {
      expect(skipsTokenRefresh(url)).toBe(true)
    }
    for (const url of ['/auth/ws-token', '/auth/switch-org', '/contacts', undefined]) {
      expect(skipsTokenRefresh(url)).toBe(false)
    }
  })
})

describe('api 401 handling', () => {
  let originalAdapter: typeof api.defaults.adapter
  let refresh: ReturnType<typeof vi.spyOn>

  beforeEach(() => {
    originalAdapter = api.defaults.adapter
    clearAuth.mockClear()
    refresh?.mockRestore()
    // Web Locks is not in happy-dom; the plain path is what we test.
    Object.defineProperty(navigator, 'locks', { value: undefined, configurable: true })
    return () => {
      api.defaults.adapter = originalAdapter
    }
  })

  it('refreshes the token and retries /auth/ws-token after a 401', async () => {
    let wsCalls = 0
    const adapter: AxiosAdapter = (config) => {
      if (config.url === '/auth/ws-token') {
        wsCalls++
        return wsCalls === 1 ? respond(config, 401) : respond(config, 200, { data: { token: 't' } })
      }
      return respond(config, 404)
    }
    api.defaults.adapter = adapter
    refresh = vi.spyOn(axios, 'post').mockResolvedValue({ status: 200, data: {} })

    const res = await authService.getWSToken()

    expect(refresh).toHaveBeenCalledTimes(1)
    expect(String(refresh.mock.calls[0][0])).toMatch(/\/auth\/refresh$/)
    expect(wsCalls).toBe(2)
    expect(res.data).toEqual({ data: { token: 't' } })
  })

  it('does not try to refresh on a failed login', async () => {
    api.defaults.adapter = (config) => respond(config, 401)
    refresh = vi.spyOn(axios, 'post').mockResolvedValue({ status: 200, data: {} })

    await expect(api.post('/auth/login', {})).rejects.toBeInstanceOf(AxiosError)
    expect(refresh).not.toHaveBeenCalled()
  })

  it('clears the whole session when the refresh itself fails', async () => {
    api.defaults.adapter = (config) => respond(config, 401)
    refresh = vi.spyOn(axios, 'post').mockRejectedValue(new Error('revoked'))
    const assign = vi.fn()
    const location = window.location
    Object.defineProperty(window, 'location', {
      configurable: true,
      value: { ...location, set href(v: string) { assign(v) }, get href() { return '' } }
    })

    await expect(api.get('/contacts')).rejects.toBeInstanceOf(AxiosError)

    expect(clearAuth).toHaveBeenCalledTimes(1)
    expect(assign).toHaveBeenCalledWith('/login')
    Object.defineProperty(window, 'location', { configurable: true, value: location })
  })
})
