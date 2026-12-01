<script setup lang="ts">
import { ref, computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { Card, CardContent, CardHeader } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import StatusDot from '@/components/shared/StatusDot.vue'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { PageHeader, SearchInput, DeleteConfirmDialog, DataTable, IconButton, ErrorState, type Column } from '@/components/shared'
import { cannedResponsesService, type CannedResponse } from '@/services/api'
import { toast } from 'vue-sonner'
import { Plus, MessageSquareText, Pencil, Trash2, Copy } from 'lucide-vue-next'
import { getErrorMessage, unwrapResponse } from '@/lib/api-utils'
import { CANNED_RESPONSE_CATEGORIES } from '@/lib/constants'
import { useListViewState } from '@/composables/useListViewState'

const { t } = useI18n()
const router = useRouter()

const deleteDialogOpen = ref(false)
const responseToDelete = ref<CannedResponse | null>(null)

function openDeleteDialog(response: CannedResponse) {
  responseToDelete.value = response
  deleteDialogOpen.value = true
}

function closeDeleteDialog() {
  deleteDialogOpen.value = false
  responseToDelete.value = null
}

// The category filter is the list's "view", so it lives in the URL with the
// search and page.
const {
  search: searchQuery, page: currentPage, total: totalItems, pageSize, setPage: handlePageChange,
  view: selectedCategory, items: cannedResponses, isLoading, error, reload: fetchItems,
} = useListViewState<unknown, CannedResponse>({
  defaultView: 'all',
  pageSize: 20,
  fetch: async (q) => {
    const response = await cannedResponsesService.list({
      search: q.search || undefined,
      category: q.view !== 'all' ? q.view : undefined,
      page: q.page,
      limit: q.limit
    })
    const data = unwrapResponse<{ canned_responses?: CannedResponse[]; total?: number }>(response)
    const items = data.canned_responses || []
    return { items, total: data.total ?? items.length }
  },
  onError: (err) => toast.error(getErrorMessage(err, t('common.failedLoad', { resource: t('resources.cannedResponses') }))),
})

const columns = computed<Column<CannedResponse>[]>(() => [
  { key: 'name', label: t('cannedResponses.name'), sortable: true },
  { key: 'category', label: t('cannedResponses.category'), sortable: true },
  { key: 'content', label: t('cannedResponses.content') },
  { key: 'usage_count', label: t('cannedResponses.used'), sortable: true },
  { key: 'status', label: t('cannedResponses.status'), sortable: true, sortKey: 'is_active' },
  { key: 'actions', label: t('common.actions'), align: 'right' },
])

const sortKey = ref('name')
const sortDirection = ref<'asc' | 'desc'>('asc')

function openCreate() { router.push('/settings/canned-responses/new') }
function openEdit(response: CannedResponse) { router.push(`/settings/canned-responses/${response.id}`) }


const isDeleting = ref(false)

async function confirmDelete() {
  if (!responseToDelete.value) return
  isDeleting.value = true
  try {
    await cannedResponsesService.delete(responseToDelete.value.id)
    toast.success(t('common.deletedSuccess', { resource: t('resources.CannedResponse') }))
    closeDeleteDialog()
    await fetchItems()
  } catch (err) {
    toast.error(getErrorMessage(err, t('common.failedDelete', { resource: t('resources.cannedResponse') })))
  } finally {
    isDeleting.value = false
  }
}

function copyToClipboard(content: string) { navigator.clipboard.writeText(content); toast.success(t('common.copiedToClipboard')) }
function getCategoryLabel(category: string): string {
  if (!category) return t('cannedResponses.uncategorized')
  return CANNED_RESPONSE_CATEGORIES.some(c => c.value === category) ? t(`cannedResponses.categories.${category}`) : category
}
</script>

<template>
  <div class="flex flex-col h-full bg-[#0a0a0b] light:bg-gray-50">
    <PageHeader :title="$t('cannedResponses.title')" :icon="MessageSquareText" :description="$t('cannedResponses.subtitle')">
      <template #actions>
        <Button size="sm" @click="openCreate"><Plus class="h-4 w-4 me-2" />{{ $t('cannedResponses.addResponse') }}</Button>
      </template>
    </PageHeader>

    <ErrorState
      v-if="error && !isLoading"
      :title="$t('common.loadErrorTitle')"
      :description="$t('cannedResponses.errorLoadingResponses')"
      :retry-label="$t('common.retry')"
      class="flex-1"
      @retry="fetchItems"
    />

    <ScrollArea v-else class="flex-1">
      <div class="p-6">
        <div>
          <Card>
            <CardHeader class="pb-4">
              <div class="flex items-center justify-end flex-wrap gap-4">
                <div class="flex items-center gap-2">
                  <Select v-model="selectedCategory">
                    <SelectTrigger class="w-[150px]" :aria-label="$t('common.all')"><SelectValue :placeholder="$t('common.all')" /></SelectTrigger>
                    <SelectContent>
                      <SelectItem value="all">{{ $t('cannedResponses.allCategories') }}</SelectItem>
                      <SelectItem v-for="cat in CANNED_RESPONSE_CATEGORIES" :key="cat.value" :value="cat.value">{{ $t(`cannedResponses.categories.${cat.value}`) }}</SelectItem>
                    </SelectContent>
                  </Select>
                  <SearchInput v-model="searchQuery" :placeholder="$t('cannedResponses.searchResponses') + '...'" class="w-64" />
                </div>
              </div>
            </CardHeader>
            <CardContent>
              <DataTable
                :items="cannedResponses"
                :columns="columns"
                :is-loading="isLoading"
                :empty-icon="MessageSquareText"
                :empty-title="$t('cannedResponses.noResponsesFound')"
                :empty-description="$t('cannedResponses.noResponsesFoundDesc')"
                v-model:sort-key="sortKey"
                v-model:sort-direction="sortDirection"
                server-pagination
                :current-page="currentPage"
                :total-items="totalItems"
                :page-size="pageSize"
                :item-name="$t('resources.cannedResponses')"
                @page-change="handlePageChange"
              >
                <template #cell-name="{ item: response }">
                  <RouterLink :to="`/settings/canned-responses/${response.id}`" class="hover:opacity-80">
                    <div>
                      <span class="font-medium">{{ response.name }}</span>
                      <p v-if="response.shortcut" class="text-xs font-mono text-muted-foreground">/{{ response.shortcut }}</p>
                    </div>
                  </RouterLink>
                </template>
                <template #cell-category="{ item: response }">
                  <Badge variant="outline" class="text-xs">{{ getCategoryLabel(response.category) }}</Badge>
                </template>
                <template #cell-content="{ item: response }">
                  <p class="text-sm text-muted-foreground max-w-[300px] truncate">{{ response.content }}</p>
                </template>
                <template #cell-usage_count="{ item: response }">
                  <span class="text-muted-foreground">{{ response.usage_count }}</span>
                </template>
                <!--
                  Eleven of twelve responses are active, so eleven filled green
                  badges said nothing and the one retired response — the row
                  worth noticing — was the quietest mark in the column.
                -->
                <template #cell-status="{ item: response }">
                  <StatusDot
                    :label="response.is_active ? $t('common.active') : $t('common.inactive')"
                    :tone="response.is_active ? 'good' : 'neutral'"
                  />
                </template>
                <template #cell-actions="{ item: response }">
                  <div class="flex items-center justify-end gap-1">
                    <IconButton
                      :icon="Copy"
                      :label="$t('cannedResponses.copyContent')"
                      class="h-8 w-8"
                      @click="copyToClipboard(response.content)"
                    />
                    <IconButton
                      :icon="Pencil"
                      :label="$t('cannedResponses.editResponse')"
                      class="h-8 w-8"
                      @click="openEdit(response)"
                    />
                    <IconButton
                      :icon="Trash2"
                      :label="$t('cannedResponses.deleteResponse')"
                      variant="ghost"
                      class="h-8 w-8 text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
                      @click="openDeleteDialog(response)"
                    />
                  </div>
                </template>
                <template #empty-action>
                  <Button variant="outline" size="sm" @click="openCreate">
                    <Plus class="h-4 w-4 me-2" />{{ $t('cannedResponses.addResponse') }}
                  </Button>
                </template>
              </DataTable>
            </CardContent>
          </Card>
        </div>
      </div>
    </ScrollArea>

    <DeleteConfirmDialog v-model:open="deleteDialogOpen" :title="$t('cannedResponses.deleteTitle')" :item-name="responseToDelete?.name" :is-submitting="isDeleting" @confirm="confirmDelete" />
  </div>
</template>
