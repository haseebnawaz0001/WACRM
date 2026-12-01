import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import { rolesService, permissionsService, type Role, type Permission } from '@/services/api'
import { RESOURCE_LABELS } from '@/lib/constants'
import { unwrapResponse } from '@/lib/api-utils'

export interface CreateRoleData {
  name: string
  description?: string
  is_default?: boolean
  permissions: string[]
}

export interface UpdateRoleData {
  name?: string
  description?: string
  is_default?: boolean
  permissions?: string[]
}

export interface FetchRolesParams {
  search?: string
  page?: number
  limit?: number
}

export interface FetchRolesResponse {
  roles: Role[]
  total: number
  page: number
  limit: number
}

// Group permissions by resource for the UI
export interface PermissionGroup {
  resource: string
  label: string
  /** The area of the product this resource belongs to, from the backend. */
  area: string
  permissions: Permission[]
}

/**
 * The order areas appear in the role editor: the day-to-day work first,
 * administration last, because that is the order somebody configuring a role
 * thinks about them. Anything the backend adds that is not listed here sorts
 * to the end rather than disappearing.
 */
const AREA_ORDER = ['inbox', 'crm', 'messaging', 'calling', 'insights', 'admin', 'other']

function areaRank(area: string): number {
  const index = AREA_ORDER.indexOf(area)
  return index === -1 ? AREA_ORDER.length : index
}

export const useRolesStore = defineStore('roles', () => {
  const roles = ref<Role[]>([])
  const permissions = ref<Permission[]>([])
  const loading = ref(false)
  const error = ref<string | null>(null)

  // Group permissions by resource
  const permissionGroups = computed<PermissionGroup[]>(() => {
    const groups: Record<string, Permission[]> = {}

    for (const perm of permissions.value) {
      if (!groups[perm.resource]) {
        groups[perm.resource] = []
      }
      groups[perm.resource].push(perm)
    }

    return Object.entries(groups)
      .map(([resource, perms]) => ({
        resource,
        label: RESOURCE_LABELS[resource] || resource.charAt(0).toUpperCase() + resource.slice(1),
        area: perms[0]?.group || 'other',
        permissions: perms.sort((a, b) => a.action.localeCompare(b.action))
      }))
      // By area first: a flat alphabetical list of thirty raw resource names
      // is not a page anybody can configure a role on.
      .sort((a, b) => areaRank(a.area) - areaRank(b.area) || a.label.localeCompare(b.label))
  })

  async function fetchRoles(params?: FetchRolesParams): Promise<FetchRolesResponse> {
    loading.value = true
    error.value = null
    try {
      const response = await rolesService.list(params)
      const data = unwrapResponse<Partial<FetchRolesResponse>>(response)
      roles.value = data.roles || []
      return {
        roles: data.roles || [],
        total: data.total ?? roles.value.length,
        page: data.page ?? 1,
        limit: data.limit ?? 50
      }
    } catch (err: any) {
      error.value = err.response?.data?.message || 'Failed to fetch roles'
      throw err
    } finally {
      loading.value = false
    }
  }

  async function fetchRole(id: string): Promise<Role> {
    loading.value = true
    error.value = null
    try {
      const response = await rolesService.get(id)
      const data = unwrapResponse<Role>(response)
      return data
    } catch (err: any) {
      error.value = err.response?.data?.message || 'Failed to fetch role'
      throw err
    } finally {
      loading.value = false
    }
  }

  async function fetchPermissions(): Promise<void> {
    try {
      const response = await permissionsService.list()
      permissions.value = unwrapResponse<{ permissions?: Permission[] }>(response)?.permissions || []
    } catch (err: any) {
      error.value = err.response?.data?.message || 'Failed to fetch permissions'
      throw err
    }
  }

  async function createRole(data: CreateRoleData): Promise<Role> {
    loading.value = true
    error.value = null
    try {
      const response = await rolesService.create(data)
      const newRole = unwrapResponse<Role>(response)
      roles.value.unshift(newRole)
      return newRole
    } catch (err: any) {
      error.value = err.response?.data?.message || 'Failed to create role'
      throw err
    } finally {
      loading.value = false
    }
  }

  async function updateRole(id: string, data: UpdateRoleData): Promise<Role> {
    loading.value = true
    error.value = null
    try {
      const response = await rolesService.update(id, data)
      const updatedRole = unwrapResponse<Role>(response)
      const index = roles.value.findIndex(r => r.id === id)
      if (index !== -1) {
        roles.value[index] = updatedRole
      }
      return updatedRole
    } catch (err: any) {
      error.value = err.response?.data?.message || 'Failed to update role'
      throw err
    } finally {
      loading.value = false
    }
  }

  async function deleteRole(id: string): Promise<void> {
    loading.value = true
    error.value = null
    try {
      await rolesService.delete(id)
      roles.value = roles.value.filter(r => r.id !== id)
    } catch (err: any) {
      error.value = err.response?.data?.message || 'Failed to delete role'
      throw err
    } finally {
      loading.value = false
    }
  }

  return {
    roles,
    permissions,
    permissionGroups,
    loading,
    error,
    fetchRoles,
    fetchRole,
    fetchPermissions,
    createRole,
    updateRole,
    deleteRole
  }
})
