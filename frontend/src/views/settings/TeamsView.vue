<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { Card, CardContent, CardHeader } from '@/components/ui/card'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { PageHeader, SearchInput, DataTable, DeleteConfirmDialog, ErrorState, type Column } from '@/components/shared'
import { useTeamsStore } from '@/stores/teams'
import { useAuthStore } from '@/stores/auth'
import { useOrganizationsStore } from '@/stores/organizations'
import { type Team } from '@/services/api'
import { toast } from 'vue-sonner'
import { Plus, Pencil, Trash2, Users, RotateCcw, Scale, Hand } from 'lucide-vue-next'
import { getErrorMessage } from '@/lib/api-utils'
import { formatDate } from '@/composables/useFormatters'
import { useListViewState } from '@/composables/useListViewState'

const { t } = useI18n()

// Translation keys for the assignment strategy labels in lib/constants.
const strategyLabelKeys: Record<string, string> = {
  round_robin: 'teams.roundRobin',
  load_balanced: 'teams.loadBalanced',
  manual: 'teams.manualQueue',
}

const teamsStore = useTeamsStore()
const authStore = useAuthStore()
const organizationsStore = useOrganizationsStore()

// Search, page and sort live in the URL; each load supersedes the one before
// it (review FED-01, FE-03). Sorting is client-side, so it doesn't reload.
const {
  search: searchQuery,
  page: currentPage,
  setPage: handlePageChange,
  sortKey,
  sortDir: sortDirection,
  pageSize,
  items: teams,
  total: totalItems,
  isLoading,
  error: fetchError,
  reload: fetchTeams
} = useListViewState<never, Team>({
  pageSize: 20,
  defaultSortKey: 'name',
  defaultSortDir: 'asc',
  reloadOn: ['view', 'search', 'page', 'filter'],
  fetch: async (q) => {
    const response = await teamsStore.fetchTeams({
      search: q.search || undefined,
      page: q.page,
      limit: q.limit
    })
    return { items: response.teams, total: response.total }
  },
  onError: () => toast.error(t('common.failedLoad', { resource: t('resources.teams') }))
})

// Delete
const deleteDialogOpen = ref(false)
const teamToDelete = ref<Team | null>(null)
const isDeletingTeam = ref(false)


const canWriteTeams = computed(() => authStore.hasPermission('teams', 'write'))
const canDeleteTeams = computed(() => authStore.hasPermission('teams', 'delete'))
const columns = computed<Column<Team>[]>(() => [
  { key: 'team', label: t('teams.team'), sortable: true, sortKey: 'name' },
  { key: 'strategy', label: t('teams.strategy'), sortable: true, sortKey: 'assignment_strategy' },
  { key: 'members', label: t('teams.members'), sortable: true, sortKey: 'member_count' },
  { key: 'status', label: t('teams.status'), sortable: true, sortKey: 'is_active' },
  { key: 'created', label: t('teams.created'), sortable: true, sortKey: 'created_at' },
  { key: 'actions', label: t('common.actions'), align: 'right' },
])

function getStrategyLabel(strategy: string): string { const key = strategyLabelKeys[strategy]; return key ? t(key) : strategy }
function getStrategyIcon(strategy: string) { return { round_robin: RotateCcw, load_balanced: Scale, manual: Hand }[strategy] || RotateCcw }

function openDeleteDialog(team: Team) {
  teamToDelete.value = team
  deleteDialogOpen.value = true
}

watch(() => organizationsStore.selectedOrgId, () => void fetchTeams())

async function confirmDelete() {
  if (!teamToDelete.value) return
  isDeletingTeam.value = true
  try {
    await teamsStore.deleteTeam(teamToDelete.value.id)
    toast.success(t('common.deletedSuccess', { resource: t('resources.Team') }))
    deleteDialogOpen.value = false
    teamToDelete.value = null
    await fetchTeams()
  } catch (e) {
    toast.error(getErrorMessage(e, t('common.failedDelete', { resource: t('resources.team') })))
  } finally {
    isDeletingTeam.value = false
  }
}
</script>

<template>
  <div class="flex flex-col h-full bg-[#0a0a0b] light:bg-gray-50">
    <PageHeader :title="$t('teams.title')" :icon="Users" :description="$t('teams.subtitle')">
      <template #actions>
        <RouterLink v-if="canWriteTeams" to="/settings/teams/new"><Button size="sm"><Plus class="h-4 w-4 me-2" />{{ $t('teams.addTeam') }}</Button></RouterLink>
      </template>
    </PageHeader>

    <ErrorState
      v-if="fetchError && !isLoading"
      :title="$t('teams.fetchErrorTitle')"
      :description="$t('teams.fetchErrorDescription')"
      class="flex-1"
    >
      <template #action><Button size="sm" @click="fetchTeams">{{ $t('common.retry') }}</Button></template>
    </ErrorState>

    <ScrollArea v-else class="flex-1">
      <div class="p-6">
        <div>
          <Card>
            <CardHeader class="pb-4">
              <div class="flex items-center justify-end">
                <SearchInput v-model="searchQuery" :placeholder="$t('teams.searchTeams') + '...'" class="w-64" />
              </div>
            </CardHeader>
            <CardContent>
              <DataTable :items="teams" :columns="columns" :is-loading="isLoading" :empty-icon="Users" :empty-title="searchQuery ? $t('teams.noMatchingTeams') : $t('teams.noTeamsYet')" :empty-description="searchQuery ? $t('teams.noMatchingTeamsDesc') : $t('teams.noTeamsYetDesc')" v-model:sort-key="sortKey" v-model:sort-direction="sortDirection" server-pagination :current-page="currentPage" :total-items="totalItems" :page-size="pageSize" :item-name="$t('resources.teams')" @page-change="handlePageChange">
                <template #empty-action>
                  <RouterLink v-if="canWriteTeams" to="/settings/teams/new"><Button variant="outline" size="sm"><Plus class="h-4 w-4 me-2" />{{ $t('teams.addTeam') }}</Button></RouterLink>
                </template>
                <template #cell-team="{ item: team }">
                  <RouterLink :to="`/settings/teams/${team.id}`" class="flex items-center gap-3 hover:opacity-80">
                    <div class="h-9 w-9 rounded-full bg-primary/10 flex items-center justify-center flex-shrink-0"><Users class="h-4 w-4 text-primary" /></div>
                    <p class="font-medium truncate">{{ team.name }}</p>
                  </RouterLink>
                </template>
                <template #cell-strategy="{ item: team }">
                  <div class="flex items-center gap-2">
                    <component :is="getStrategyIcon(team.assignment_strategy)" class="h-4 w-4 text-muted-foreground" />
                    <span class="text-sm">{{ getStrategyLabel(team.assignment_strategy) }}</span>
                  </div>
                </template>
                <template #cell-members="{ item: team }">
                  <Badge variant="outline">{{ team.member_count || 0 }}</Badge>
                </template>
                <template #cell-status="{ item: team }">
                  <Badge variant="outline" :class="team.is_active ? 'border-green-600 text-green-600' : ''">{{ team.is_active ? $t('common.active') : $t('common.inactive') }}</Badge>
                </template>
                <template #cell-created="{ item: team }">
                  <span class="text-muted-foreground">{{ formatDate(team.created_at) }}</span>
                </template>
                <template #cell-actions="{ item: team }">
                  <div class="flex items-center justify-end gap-1">
                    <Tooltip><TooltipTrigger as-child><RouterLink :to="`/settings/teams/${team.id}`"><Button variant="ghost" size="icon" class="h-8 w-8" :aria-label="$t('teams.editTeamTooltip')"><Pencil class="h-4 w-4" /></Button></RouterLink></TooltipTrigger><TooltipContent>{{ $t('teams.editTeamTooltip') }}</TooltipContent></Tooltip>
                    <Tooltip v-if="canDeleteTeams"><TooltipTrigger as-child><Button variant="ghost" size="icon" class="h-8 w-8 text-muted-foreground hover:bg-destructive/10 hover:text-destructive" :aria-label="$t('teams.deleteTeamTooltip')" @click="openDeleteDialog(team)"><Trash2 class="h-4 w-4" /></Button></TooltipTrigger><TooltipContent>{{ $t('teams.deleteTeamTooltip') }}</TooltipContent></Tooltip>
                  </div>
                </template>
              </DataTable>
            </CardContent>
          </Card>
        </div>
      </div>
    </ScrollArea>

    <DeleteConfirmDialog v-model:open="deleteDialogOpen" :title="$t('teams.deleteTeam')" :item-name="teamToDelete?.name" :description="$t('teams.deleteTeamWarning')" :is-submitting="isDeletingTeam" @confirm="confirmDelete" />
  </div>
</template>
