<script setup lang="ts">
import { ref, onMounted, computed, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Badge } from '@/components/ui/badge'
import { Switch } from '@/components/ui/switch'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { PageHeader, SearchInput, DataTable, CrudFormDialog, DeleteConfirmDialog, IconButton, ErrorState, type Column } from '@/components/shared'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { useUsersStore, type User } from '@/stores/users'
import { useAuthStore } from '@/stores/auth'
import { useRolesStore } from '@/stores/roles'
import { useOrganizationsStore } from '@/stores/organizations'
import { useInvitesStore, inviteLink, type Invite } from '@/stores/invites'
import { toast } from 'vue-sonner'
import { Plus, Pencil, Trash2, UserMinus, User as UserIcon, Shield, ShieldCheck, UserCog, Users, Link, UserPlus, Loader2 } from 'lucide-vue-next'
import { getErrorMessage } from '@/lib/api-utils'
import { formatDate } from '@/composables/useFormatters'
import { ROLE_BADGE_VARIANTS } from '@/lib/constants'
import { useListViewState } from '@/composables/useListViewState'

const { t } = useI18n()

const usersStore = useUsersStore()
const authStore = useAuthStore()
const rolesStore = useRolesStore()
const organizationsStore = useOrganizationsStore()

interface UserFormData {
  email: string
  password: string
  full_name: string
  role_id: string
  is_active: boolean
  is_super_admin: boolean
}

const defaultFormData: UserFormData = { email: '', password: '', full_name: '', role_id: '', is_active: true, is_super_admin: false }

const isSubmitting = ref(false)
const isDialogOpen = ref(false)
const deleteDialogOpen = ref(false)
const userToDelete = ref<User | null>(null)
const formData = ref<UserFormData>({ ...defaultFormData })
function openDeleteDialog(user: User) { userToDelete.value = user; deleteDialogOpen.value = true }
function closeDialog() { isDialogOpen.value = false; formData.value = { ...defaultFormData } }
function closeDeleteDialog() { deleteDialogOpen.value = false; userToDelete.value = null }

const isDeleting = ref(false)
const onlineCount = ref(0)

// Filters. Radix's <SelectItem> can't take value="", so use a sentinel for
// "no role filter" and translate it to undefined before hitting the API.
const ALL_ROLES = '__all'
const roleFilter = ref<string>(ALL_ROLES)
const onlineOnly = ref(false)

const {
  search: searchQuery, page: currentPage, total: totalItems, pageSize, setPage: handlePageChange,
  items: users, isLoading, error, reload: fetchUsers,
} = useListViewState<unknown, User>({
  pageSize: 20,
  fetch: async (q) => {
    const response = await usersStore.fetchUsers({
      search: q.search || undefined,
      page: q.page,
      limit: q.limit,
      role_id: roleFilter.value === ALL_ROLES ? undefined : roleFilter.value,
      online_only: onlineOnly.value || undefined,
    })
    onlineCount.value = response.online_count
    return { items: response.users, total: response.total }
  },
  onError: () => toast.error(t('common.failedLoad', { resource: t('resources.users') })),
})

// Re-fetch (and reset to page 1) whenever a filter changes.
watch([roleFilter, onlineOnly], () => {
  if (currentPage.value !== 1) handlePageChange(1)
  else fetchUsers()
})

const columns = computed<Column<User>[]>(() => [
  { key: 'user', label: t('users.user'), width: 'w-[280px]', sortable: true, sortKey: 'full_name' },
  { key: 'email', label: t('common.email'), sortable: true, sortKey: 'email' },
  { key: 'role', label: t('users.role'), sortable: true, sortKey: 'role.name' },
  { key: 'status', label: t('users.status'), sortable: true, sortKey: 'is_active' },
  { key: 'created', label: t('users.created'), sortable: true, sortKey: 'created_at' },
  { key: 'actions', label: t('common.actions'), align: 'right' },
])

// Sorting state
const sortKey = ref('full_name')
const sortDirection = ref<'asc' | 'desc'>('asc')

const currentUserId = computed(() => authStore.user?.id)
const isSuperAdmin = computed(() => authStore.user?.is_super_admin || false)
const getDefaultRoleId = () => rolesStore.roles.find(r => r.name === 'agent' && r.is_system)?.id || ''

function openCreateDialog() { formData.value = { ...defaultFormData, role_id: getDefaultRoleId() }; isDialogOpen.value = true }

watch(() => organizationsStore.selectedOrgId, () => { fetchUsers(); rolesStore.fetchRoles() })
onMounted(() => { rolesStore.fetchRoles() })

async function createUser() {
  if (!formData.value.email.trim() || !formData.value.full_name.trim()) { toast.error(t('users.fillEmailName')); return }
  if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(formData.value.email.trim())) { toast.error(t('validation.email')); return }
  if (!formData.value.password.trim()) { toast.error(t('users.passwordRequired')); return }
  if (!formData.value.role_id) { toast.error(t('users.selectRoleRequired')); return }

  isSubmitting.value = true
  try {
    await usersStore.createUser({
      email: formData.value.email,
      password: formData.value.password,
      full_name: formData.value.full_name,
      role_id: formData.value.role_id || undefined,
      is_super_admin: isSuperAdmin.value && formData.value.is_super_admin ? true : undefined,
    })
    toast.success(t('common.createdSuccess', { resource: t('resources.User') }))
    closeDialog()
    await fetchUsers()
  } catch (e) { toast.error(getErrorMessage(e, t('common.failedSave', { resource: t('resources.user') }))) }
  finally { isSubmitting.value = false }
}

async function confirmDelete() {
  if (!userToDelete.value) return
  const isMemberRemoval = userToDelete.value.is_member
  isDeleting.value = true
  try {
    await usersStore.deleteUser(userToDelete.value.id)
    toast.success(isMemberRemoval ? t('users.memberRemoved') : t('common.deletedSuccess', { resource: t('resources.User') }))
    closeDeleteDialog()
    await fetchUsers()
  } catch (e) {
    toast.error(getErrorMessage(e, t('common.failedDelete', { resource: t('resources.user') })))
  } finally {
    isDeleting.value = false
  }
}

function getRoleBadgeVariant(name: string): 'default' | 'secondary' | 'outline' { return ROLE_BADGE_VARIANTS[name.toLowerCase()] || 'outline' }
function getRoleIcon(name: string) { return { admin: ShieldCheck, manager: Shield }[name.toLowerCase()] || UserCog }
function getRoleName(user: User) { return user.role?.name || t('users.noRole') }

// Add existing user dialog
const isAddExistingOpen = ref(false)
const addExistingEmail = ref('')
const addExistingRoleId = ref('')
const isAddExistingSubmitting = ref(false)

function openAddExistingDialog() {
  addExistingEmail.value = ''
  addExistingRoleId.value = ''
  isAddExistingOpen.value = true
}

async function submitAddExisting() {
  if (!addExistingEmail.value.trim()) {
    toast.error(t('users.enterEmail'))
    return
  }
  isAddExistingSubmitting.value = true
  try {
    await organizationsStore.addMember({
      email: addExistingEmail.value.trim(),
      role_id: addExistingRoleId.value || undefined,
    })
    toast.success(t('users.existingUserAdded'))
    isAddExistingOpen.value = false
    await fetchUsers()
  } catch (e) {
    toast.error(getErrorMessage(e, t('users.addExistingFailed')))
  } finally {
    isAddExistingSubmitting.value = false
  }
}

// Invites (code review SEC-07). The old permanent "/register?org=<id>" link let
// anyone who had ever seen it join; an invite expires, can be cancelled, and
// can be limited to one address.
const invitesStore = useInvitesStore()
const isInviteOpen = ref(false)
const inviteEmail = ref('')
const inviteRoleId = ref('')
const inviteDays = ref('7')
const inviteUses = ref(1)
const inviteSubmitting = ref(false)
const createdInviteLink = ref('')
const openInvites = computed(() => invitesStore.invites.filter(i => i.status === 'active'))

function openInviteDialog() {
  inviteEmail.value = ''
  inviteRoleId.value = getDefaultRoleId()
  inviteDays.value = '7'
  inviteUses.value = 1
  createdInviteLink.value = ''
  isInviteOpen.value = true
  invitesStore.fetchInvites().catch(() => toast.error(t('users.invitesLoadFailed')))
}

async function submitInvite() {
  const email = inviteEmail.value.trim()
  if (email && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) { toast.error(t('validation.email')); return }
  inviteSubmitting.value = true
  try {
    const { token } = await invitesStore.createInvite({
      email: email || undefined,
      role_id: inviteRoleId.value || undefined,
      expires_in_days: Number(inviteDays.value),
      max_uses: email ? 1 : Math.max(1, Math.min(100, Number(inviteUses.value) || 1)),
    })
    createdInviteLink.value = inviteLink(token)
    await copyCreatedLink()
  } catch (e) {
    toast.error(getErrorMessage(e, t('users.inviteCreateFailed')))
  } finally {
    inviteSubmitting.value = false
  }
}

async function copyCreatedLink() {
  try {
    await navigator.clipboard.writeText(createdInviteLink.value)
    toast.success(t('users.inviteLinkCopied'))
  } catch {
    toast.error(t('common.clipboardFailed'))
  }
}

async function cancelInvite(id: string) {
  try {
    await invitesStore.revokeInvite(id)
    toast.success(t('users.inviteCancelled'))
  } catch (e) {
    toast.error(getErrorMessage(e, t('users.inviteCancelFailed')))
  }
}

function inviteSummary(inv: Invite) {
  const who = inv.email || t('users.inviteAnyone', { used: inv.use_count, max: inv.max_uses })
  return `${who} · ${inv.role_name || t('users.noRole')} · ${t('users.inviteExpires', { date: formatDate(inv.expires_at) })}`
}
</script>

<template>
  <div class="flex flex-col h-full bg-[#0a0a0b] light:bg-gray-50">
    <PageHeader :title="$t('users.title')" :icon="Users" :description="$t('users.subtitle')">
      <template #actions>
        <Button v-if="authStore.hasPermission('users', 'write')" variant="outline" size="sm" @click="openInviteDialog"><Link class="h-4 w-4 mr-2" />{{ $t('users.invitePeople') }}</Button>
        <Button v-if="organizationsStore.isMultiOrg && authStore.hasPermission('organizations', 'assign')" variant="outline" size="sm" @click="openAddExistingDialog"><UserPlus class="h-4 w-4 mr-2" />{{ $t('users.addExistingUser') }}</Button>
        <Button size="sm" @click="openCreateDialog"><Plus class="h-4 w-4 mr-2" />{{ $t('users.addUser') }}</Button>
      </template>
    </PageHeader>

    <!-- Error State -->
    <ErrorState
      v-if="error && !isLoading"
      :title="$t('common.loadErrorTitle')"
      :description="$t('common.loadErrorDescription')"
      :retry-label="$t('common.retryLoad')"
      class="flex-1"
      @retry="fetchUsers"
    />

    <ScrollArea v-else class="flex-1">
      <div class="p-6">
        <div>
          <Card>
            <CardHeader>
              <div class="flex items-center justify-between flex-wrap gap-4">
                <div>
                  <div class="flex items-center gap-2">
                    <CardTitle>{{ $t('users.yourUsers') }}</CardTitle>
                    <Badge variant="outline" class="border-green-600 text-green-600 gap-1.5">
                      <span class="inline-block h-2 w-2 rounded-full bg-green-600" />
                      {{ onlineCount }} {{ $t('users.online', 'online') }}
                    </Badge>
                  </div>
                  <CardDescription>{{ $t('users.subtitle') }}. <RouterLink to="/settings/roles" class="link">{{ $t('users.manageRoles') }}</RouterLink></CardDescription>
                </div>
                <div class="flex items-center gap-3 flex-wrap">
                  <Select v-model="roleFilter">
                    <SelectTrigger class="w-44 h-9" :aria-label="$t('users.allRoles')">
                      <SelectValue :placeholder="$t('users.allRoles', 'All roles')" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem :value="ALL_ROLES">{{ $t('users.allRoles', 'All roles') }}</SelectItem>
                      <SelectItem v-for="role in rolesStore.roles" :key="role.id" :value="role.id" class="capitalize">
                        {{ role.name }}
                      </SelectItem>
                    </SelectContent>
                  </Select>
                  <label class="flex items-center gap-2 text-sm">
                    <Switch :checked="onlineOnly" @update:checked="onlineOnly = $event" />
                    <span>{{ $t('users.onlineOnly', 'Online only') }}</span>
                  </label>
                  <SearchInput v-model="searchQuery" :placeholder="$t('users.searchUsers') + '...'" class="w-64" />
                </div>
              </div>
            </CardHeader>
            <CardContent>
              <DataTable :items="users" :columns="columns" :is-loading="isLoading" :empty-icon="UserIcon" :empty-title="searchQuery ? $t('users.noMatchingUsers') : $t('users.noUsersFound')" :empty-description="searchQuery ? $t('users.noMatchingUsersDesc') : $t('users.noUsersFoundDesc')" v-model:sort-key="sortKey" v-model:sort-direction="sortDirection" server-pagination :current-page="currentPage" :total-items="totalItems" :page-size="pageSize" :item-name="$t('resources.users')" @page-change="handlePageChange">
                <template #cell-user="{ item: user }">
                  <RouterLink :to="`/settings/users/${user.id}`" class="flex items-center gap-3 hover:opacity-80">
                    <div class="h-9 w-9 rounded-full bg-primary/10 flex items-center justify-center flex-shrink-0">
                      <component :is="getRoleIcon(getRoleName(user))" class="h-4 w-4 text-primary" />
                    </div>
                    <div class="min-w-0">
                      <!--
                        The name gets the room, and the badges take what is
                        left. They were peers in a flex row, so three of them on
                        one person squeezed the name to "Ad…" — the one thing in
                        the row nobody can guess — and wrapped "Super Admin"
                        onto two lines, which made that row taller than the
                        rest.
                      -->
                      <div class="flex min-w-0 items-center gap-2">
                        <p class="min-w-0 flex-1 truncate font-medium">{{ user.full_name }}</p>
                        <div class="flex shrink-0 items-center gap-1.5">
                          <Badge v-if="user.id === currentUserId" variant="outline" class="whitespace-nowrap text-xs">{{ $t('users.you') }}</Badge>
                          <Badge v-if="user.is_super_admin" variant="secondary" class="whitespace-nowrap text-xs">{{ $t('users.superAdmin') }}</Badge>
                          <Badge v-if="user.is_member" variant="secondary" class="whitespace-nowrap text-xs">{{ $t('users.member') }}</Badge>
                        </div>
                      </div>
                    </div>
                  </RouterLink>
                </template>
                <template #cell-email="{ item: user }">
                  <span class="text-sm text-muted-foreground truncate">{{ user.email }}</span>
                </template>
                <template #cell-role="{ item: user }">
                  <Badge :variant="getRoleBadgeVariant(getRoleName(user))" class="capitalize">{{ getRoleName(user) }}</Badge>
                </template>
                <template #cell-status="{ item: user }">
                  <!-- Inactive is the exception worth seeing. Active was the
                       coloured one on eight of nine rows, which is a colour
                       spent on the answer you already expected. -->
                  <Badge
                    variant="outline"
                    :class="user.is_active ? '' : 'border-amber-600/50 text-amber-500'"
                  >{{ user.is_active ? $t('common.active') : $t('common.inactive') }}</Badge>
                </template>
                <template #cell-created="{ item: user }">
                  <span class="text-muted-foreground">{{ formatDate(user.created_at) }}</span>
                </template>
                <template #cell-actions="{ item: user }">
                  <div class="flex items-center justify-end gap-1">
                    <RouterLink :to="`/settings/users/${user.id}`">
                      <IconButton :icon="Pencil" :label="$t('users.editUserTooltip')" class="h-8 w-8" />
                    </RouterLink>
                    <IconButton
                      :label="user.is_member
                        ? $t('users.removeMemberTooltip')
                        : (user.id === currentUserId ? $t('users.cantDeleteYourself') : $t('users.deleteUserTooltip'))"
                      class="h-8 w-8 text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
                      :disabled="user.id === currentUserId"
                      @click="openDeleteDialog(user)"
                    >
                      <component :is="user.is_member ? UserMinus : Trash2" class="h-4 w-4" />
                    </IconButton>
                  </div>
                </template>
                <template #empty-action>
                  <Button variant="outline" size="sm" @click="openCreateDialog"><Plus class="h-4 w-4 mr-2" />{{ $t('users.addUser') }}</Button>
                </template>
              </DataTable>
            </CardContent>
          </Card>
        </div>
      </div>
    </ScrollArea>

    <CrudFormDialog v-model:open="isDialogOpen" :is-editing="false" :is-submitting="isSubmitting" :edit-title="$t('users.editUserTitle')" :create-title="$t('users.addUserTitle')" :edit-description="$t('users.editUserDesc')" :create-description="$t('users.addUserDesc')" :edit-submit-label="$t('users.updateUser')" :create-submit-label="$t('users.createUser')" @submit="createUser">
      <div class="space-y-4">
        <div class="space-y-2"><Label for="full_name">{{ $t('users.fullName') }} <span class="text-destructive">*</span></Label><Input id="full_name" v-model="formData.full_name" :placeholder="$t('users.fullNamePlaceholder')" /></div>
        <div class="space-y-2"><Label for="email">{{ $t('common.email') }} <span class="text-destructive">*</span></Label><Input id="email" v-model="formData.email" type="email" :placeholder="$t('users.emailPlaceholder')" /></div>
        <div class="space-y-2"><Label for="password">{{ $t('users.password') }} <span class="text-destructive">*</span></Label><Input id="password" v-model="formData.password" type="password" :placeholder="$t('users.passwordPlaceholder')" /></div>
        <div class="space-y-2">
          <Label for="role">{{ $t('users.role') }} <span class="text-destructive">*</span></Label>
          <Select v-model="formData.role_id">
            <SelectTrigger :aria-label="$t('users.role')">
              <SelectValue :placeholder="$t('users.selectRole')">
                <template v-if="formData.role_id">
                  <span class="capitalize">{{ rolesStore.roles.find(r => r.id === formData.role_id)?.name }}</span>
                  <Badge v-if="rolesStore.roles.find(r => r.id === formData.role_id)?.is_system" variant="secondary" class="text-xs ml-2">{{ $t('users.system') }}</Badge>
                </template>
              </SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem v-for="role in rolesStore.roles" :key="role.id" :value="role.id">
                <div class="flex items-center gap-2">
                  <span class="capitalize">{{ role.name }}</span>
                  <Badge v-if="role.is_system" variant="secondary" class="text-xs">{{ $t('users.system') }}</Badge>
                </div>
              </SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div v-if="isSuperAdmin" class="flex items-center justify-between border-t pt-4"><div><Label for="is_super_admin" class="font-normal cursor-pointer">{{ $t('users.superAdminLabel') }}</Label><p class="text-xs text-muted-foreground">{{ $t('users.superAdminDesc') }}</p></div><Switch id="is_super_admin" :checked="formData.is_super_admin" @update:checked="formData.is_super_admin = $event" /></div>
      </div>
    </CrudFormDialog>

    <DeleteConfirmDialog v-model:open="deleteDialogOpen" :title="userToDelete?.is_member ? $t('users.removeMember') : $t('users.deleteUser')" :description="userToDelete?.is_member ? $t('users.removeMemberWarning') : undefined" :item-name="userToDelete?.full_name" :is-submitting="isDeleting" @confirm="confirmDelete" />

    <!-- Add Existing User Dialog -->
    <Dialog v-model:open="isAddExistingOpen">
      <DialogContent class="max-w-md">
        <DialogHeader>
          <DialogTitle>{{ $t('users.addExistingUserTitle') }}</DialogTitle>
          <DialogDescription>{{ $t('users.addExistingUserDesc') }}</DialogDescription>
        </DialogHeader>
        <div class="space-y-4 py-4">
          <div class="space-y-2">
            <Label for="existing-email">{{ $t('common.email') }} <span class="text-destructive">*</span></Label>
            <Input id="existing-email" v-model="addExistingEmail" type="email" :placeholder="$t('users.existingEmailPlaceholder')" />
          </div>
          <div class="space-y-2">
            <Label>{{ $t('users.role') }}</Label>
            <Select v-model="addExistingRoleId">
              <SelectTrigger :aria-label="$t('users.selectRole')">
                <SelectValue :placeholder="$t('users.selectRole')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem v-for="role in rolesStore.roles" :key="role.id" :value="role.id">
                  <span class="capitalize">{{ role.name }}</span>
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" @click="isAddExistingOpen = false">{{ $t('common.cancel') }}</Button>
          <Button @click="submitAddExisting" :disabled="isAddExistingSubmitting || !addExistingEmail.trim()">
            <Loader2 v-if="isAddExistingSubmitting" class="h-4 w-4 mr-2 animate-spin" />
            {{ $t('users.addExistingUser') }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <!-- Invite people -->
    <Dialog v-model:open="isInviteOpen">
      <DialogContent class="max-w-lg">
        <DialogHeader>
          <DialogTitle>{{ $t('users.invitePeople') }}</DialogTitle>
          <DialogDescription>{{ $t('users.inviteDesc') }}</DialogDescription>
        </DialogHeader>

        <div v-if="createdInviteLink" class="space-y-3 py-2">
          <Label for="invite-link">{{ $t('users.inviteLinkReady') }}</Label>
          <div class="flex gap-2">
            <Input id="invite-link" :model-value="createdInviteLink" readonly class="font-mono text-xs" />
            <Button variant="outline" @click="copyCreatedLink">{{ $t('users.copyLink') }}</Button>
          </div>
          <p class="text-xs text-muted-foreground">{{ $t('users.inviteLinkOnce') }}</p>
        </div>

        <div v-else class="space-y-4 py-2">
          <div class="space-y-2">
            <Label for="invite-email">{{ $t('users.inviteEmailLabel') }}</Label>
            <Input id="invite-email" v-model="inviteEmail" type="email" :placeholder="$t('users.existingEmailPlaceholder')" />
            <p class="text-xs text-muted-foreground">{{ $t('users.inviteEmailHint') }}</p>
          </div>
          <div class="space-y-2">
            <Label>{{ $t('users.role') }}</Label>
            <Select v-model="inviteRoleId">
              <SelectTrigger :aria-label="$t('users.selectRole')">
                <SelectValue :placeholder="$t('users.selectRole')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem v-for="role in rolesStore.roles" :key="role.id" :value="role.id">
                  <span class="capitalize">{{ role.name }}</span>
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div class="grid grid-cols-2 gap-4">
            <div class="space-y-2">
              <Label>{{ $t('users.inviteExpiresIn') }}</Label>
              <Select v-model="inviteDays">
                <SelectTrigger :aria-label="$t('users.inviteExpiresIn')"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="1">{{ $t('users.inviteOneDay') }}</SelectItem>
                  <SelectItem value="7">{{ $t('users.inviteDays', { n: 7 }) }}</SelectItem>
                  <SelectItem value="30">{{ $t('users.inviteDays', { n: 30 }) }}</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div class="space-y-2">
              <Label for="invite-uses">{{ $t('users.inviteUses') }}</Label>
              <Input id="invite-uses" v-model.number="inviteUses" type="number" min="1" max="100" :disabled="!!inviteEmail.trim()" />
            </div>
          </div>
        </div>

        <div v-if="openInvites.length" class="border-t pt-3 space-y-2">
          <p class="text-sm font-medium">{{ $t('users.openInvites') }}</p>
          <ul class="space-y-1 max-h-48 overflow-y-auto">
            <li v-for="inv in openInvites" :key="inv.id" class="flex items-center justify-between gap-2 text-sm">
              <span class="min-w-0 truncate text-muted-foreground">{{ inviteSummary(inv) }}</span>
              <Button variant="ghost" size="sm" class="shrink-0" @click="cancelInvite(inv.id)">{{ $t('users.cancelInvite') }}</Button>
            </li>
          </ul>
        </div>

        <DialogFooter>
          <Button variant="outline" @click="isInviteOpen = false">{{ createdInviteLink ? $t('users.done') : $t('common.cancel') }}</Button>
          <Button v-if="createdInviteLink" @click="createdInviteLink = ''">{{ $t('users.inviteAnother') }}</Button>
          <Button v-else :disabled="inviteSubmitting" @click="submitInvite">
            <Loader2 v-if="inviteSubmitting" class="h-4 w-4 mr-2 animate-spin" />
            {{ $t('users.createInviteLink') }}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>
