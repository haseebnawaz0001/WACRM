import { defineStore } from 'pinia'
import { ref } from 'vue'
import { api } from '@/services/api'
import { unwrapResponse } from '@/lib/api-utils'

// Organization invites (code review SEC-07). An invite replaces the old
// permanent "/register?org=<id>" link: it expires, can be cancelled, and can be
// limited to one email address and a number of people.

export type InviteStatus = 'active' | 'expired' | 'revoked' | 'used'

export interface Invite {
  id: string
  email?: string
  role_id?: string
  role_name?: string
  expires_at: string
  max_uses: number
  use_count: number
  status: InviteStatus
  created_at: string
}

export interface CreateInviteData {
  email?: string
  role_id?: string
  expires_in_days?: number
  max_uses?: number
}

export interface InvitePreview {
  organization_name: string
  email?: string
  role_name?: string
  expires_at: string
}

/** The sign-up link for an invite token. */
export function inviteLink(token: string): string {
  const basePath = ((window as any).__BASE_PATH__ ?? '').replace(/\/$/, '')
  return `${window.location.origin}${basePath}/register?invite=${encodeURIComponent(token)}`
}

export const useInvitesStore = defineStore('invites', () => {
  const invites = ref<Invite[]>([])
  const loading = ref(false)

  async function fetchInvites(): Promise<void> {
    loading.value = true
    try {
      const response = await api.get('/invites')
      invites.value = unwrapResponse<{ invites?: Invite[] }>(response)?.invites || []
    } finally {
      loading.value = false
    }
  }

  /** Creates an invite and returns its token. The token is shown only once. */
  async function createInvite(data: CreateInviteData): Promise<{ invite: Invite; token: string }> {
    const response = await api.post('/invites', data)
    const result = unwrapResponse<{ invite: Invite; token: string }>(response)
    invites.value = [result.invite, ...invites.value]
    return result
  }

  async function revokeInvite(id: string): Promise<void> {
    await api.delete(`/invites/${id}`)
    const inv = invites.value.find(i => i.id === id)
    if (inv) inv.status = 'revoked'
  }

  async function fetchPreview(token: string): Promise<InvitePreview> {
    const response = await api.get(`/auth/invites/${encodeURIComponent(token)}`)
    return unwrapResponse<InvitePreview>(response)
  }

  return { invites, loading, fetchInvites, createInvite, revokeInvite, fetchPreview }
})
