<script setup lang="ts">
import { ref, computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { Card, CardContent, CardHeader } from '@/components/ui/card'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { TagBadge } from '@/components/ui/tag-badge'
import { PageHeader, SearchInput, DataTable, CrudFormDialog, DeleteConfirmDialog, IconButton, ErrorState, type Column } from '@/components/shared'
import type { Tag } from '@/services/api'
import { useTagsStore } from '@/stores/tags'
import { toast } from 'vue-sonner'
import { Plus, Tags, Pencil, Trash2 } from 'lucide-vue-next'
import { getErrorMessage } from '@/lib/api-utils'
import { TAG_COLORS } from '@/lib/constants'
import { formatDate } from '@/composables/useFormatters'
import { useListViewState } from '@/composables/useListViewState'

const { t } = useI18n()
const tagsStore = useTagsStore()

interface TagFormData {
  name: string
  color: string
}

const defaultFormData: TagFormData = { name: '', color: 'gray' }

const isDeleting = ref(false)
const isSubmitting = ref(false)
const isDialogOpen = ref(false)
const editingTag = ref<Tag | null>(null)
const deleteDialogOpen = ref(false)
const tagToDelete = ref<Tag | null>(null)
const formData = ref<TagFormData>({ ...defaultFormData })

function openCreateDialog() {
  editingTag.value = null
  formData.value = { ...defaultFormData }
  isDialogOpen.value = true
}

function openDeleteDialog(tag: Tag) {
  tagToDelete.value = tag
  deleteDialogOpen.value = true
}

function closeDialog() {
  isDialogOpen.value = false
  editingTag.value = null
  formData.value = { ...defaultFormData }
}

function closeDeleteDialog() {
  deleteDialogOpen.value = false
  tagToDelete.value = null
}

const {
  search: searchQuery, page: currentPage, total: totalItems, pageSize, setPage: handlePageChange,
  items: tags, isLoading, error, reload: fetchTags,
} = useListViewState<unknown, Tag>({
  pageSize: 20,
  fetch: async (q) => {
    const response = await tagsStore.fetchTags({
      search: q.search || undefined,
      page: q.page,
      limit: q.limit
    })
    return { items: response.tags, total: response.total }
  },
  onError: (e) => toast.error(getErrorMessage(e, t('common.failedLoad', { resource: t('resources.tags') }))),
})

// Sorting state
const sortKey = ref('name')
const sortDirection = ref<'asc' | 'desc'>('asc')

const columns = computed<Column<Tag>[]>(() => [
  { key: 'name', label: t('tags.tag'), sortable: true },
  { key: 'created_at', label: t('tags.created'), sortable: true },
  { key: 'actions', label: t('common.actions'), align: 'right' },
])

function openEditDialog(tag: Tag) {
  editingTag.value = tag
  formData.value = { name: tag.name, color: tag.color || 'gray' }
  isDialogOpen.value = true
}

async function saveTag() {
  if (!formData.value.name.trim()) {
    toast.error(t('tags.nameRequired'))
    return
  }
  isSubmitting.value = true
  try {
    if (editingTag.value) {
      await tagsStore.updateTag(editingTag.value.name, formData.value)
      toast.success(t('common.updatedSuccess', { resource: t('resources.Tag') }))
    } else {
      await tagsStore.createTag(formData.value)
      toast.success(t('common.createdSuccess', { resource: t('resources.Tag') }))
    }
    closeDialog()
    // Refresh from server to keep pagination in sync
    await fetchTags()
  } catch (error) {
    toast.error(getErrorMessage(error, t('common.failedSave', { resource: t('resources.tag') })))
  } finally {
    isSubmitting.value = false
  }
}

async function confirmDelete() {
  if (!tagToDelete.value) return
  isDeleting.value = true
  try {
    await tagsStore.deleteTag(tagToDelete.value.name)
    toast.success(t('common.deletedSuccess', { resource: t('resources.Tag') }))
    closeDeleteDialog()
    // Refresh from server to keep pagination in sync
    await fetchTags()
  } catch (e) {
    toast.error(getErrorMessage(e, t('common.failedDelete', { resource: t('resources.tag') })))
  } finally {
    isDeleting.value = false
  }
}
</script>

<template>
  <div class="flex flex-col h-full bg-[#0a0a0b] light:bg-gray-50">
    <PageHeader :title="$t('tags.title')" :description="$t('tags.subtitle')" :icon="Tags">
      <template #actions>
        <Button size="sm" @click="openCreateDialog"><Plus class="h-4 w-4 me-2" />{{ $t('tags.addTag') }}</Button>
      </template>
    </PageHeader>

    <!-- Error State -->
    <ErrorState
      v-if="error && !isLoading"
      :title="$t('common.loadErrorTitle')"
      :description="$t('common.loadErrorDescription')"
      :retry-label="$t('common.retryLoad')"
      class="flex-1"
      @retry="fetchTags"
    />

    <ScrollArea v-else class="flex-1">
      <div class="p-6">
        <div class="max-w-6xl mx-auto">
          <Card>
            <!-- The page header already says "Tags / Manage organization tags
                 for contacts"; this said "Organization Tags / Create and manage
                 tags to organize your contacts". -->
            <CardHeader class="pb-4">
              <div class="flex items-center justify-end flex-wrap gap-4">
                <SearchInput v-model="searchQuery" :placeholder="$t('tags.searchTags') + '...'" class="w-64" />
              </div>
            </CardHeader>
            <CardContent>
              <DataTable
                :items="tags"
                :columns="columns"
                :is-loading="isLoading"
                :empty-icon="Tags"
                :empty-title="searchQuery ? $t('tags.noMatchingTags') : $t('tags.noTagsYet')"
                :empty-description="searchQuery ? $t('tags.noMatchingTagsDesc') : $t('tags.noTagsYetDesc')"
                v-model:sort-key="sortKey"
                v-model:sort-direction="sortDirection"
                server-pagination
                :current-page="currentPage"
                :total-items="totalItems"
                :page-size="pageSize"
                :item-name="$t('resources.tags')"
                @page-change="handlePageChange"
              >
                <template #cell-name="{ item: tag }">
                  <TagBadge :color="tag.color">{{ tag.name }}</TagBadge>
                </template>
                <template #cell-created_at="{ item: tag }">
                  <span class="text-muted-foreground">{{ formatDate(tag.created_at) }}</span>
                </template>
                <template #cell-actions="{ item: tag }">
                  <div class="flex items-center justify-end gap-1">
                    <IconButton :icon="Pencil" :label="$t('tags.editTag')" class="h-8 w-8" @click="openEditDialog(tag)" />
                    <IconButton :label="$t('tags.deleteTag')" class="h-8 w-8 text-muted-foreground hover:bg-destructive/10 hover:text-destructive" @click="openDeleteDialog(tag)">
                      <Trash2 class="h-4 w-4" />
                    </IconButton>
                  </div>
                </template>
                <template #empty-action>
                  <Button variant="outline" size="sm" @click="openCreateDialog">
                    <Plus class="h-4 w-4 me-2" />
                    {{ $t('tags.addTag') }}
                  </Button>
                </template>
              </DataTable>
            </CardContent>
          </Card>
        </div>
      </div>
    </ScrollArea>

    <CrudFormDialog
      v-model:open="isDialogOpen"
      :is-editing="!!editingTag"
      :is-submitting="isSubmitting"
      :edit-title="$t('tags.editTagTitle')"
      :create-title="$t('tags.createTagTitle')"
      :edit-description="$t('tags.editTagDesc')"
      :create-description="$t('tags.createTagDesc')"
      max-width="max-w-md"
      @submit="saveTag"
    >
      <div class="space-y-4">
        <div class="space-y-2">
          <Label>{{ $t('tags.name') }} <span class="text-destructive">*</span></Label>
          <Input v-model="formData.name" :placeholder="$t('tags.namePlaceholder')" maxlength="50" />
          <p class="text-xs text-muted-foreground">{{ $t('tags.maxCharacters') }}</p>
        </div>
        <div class="space-y-2">
          <Label>{{ $t('tags.color') }}</Label>
          <Select v-model="formData.color" :default-value="formData.color">
            <SelectTrigger :aria-label="$t('tags.selectColor')">
              <SelectValue :placeholder="$t('tags.selectColor')" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem v-for="color in TAG_COLORS" :key="color.value" :value="color.value" :text-value="$t(`tags.colors.${color.value}`)">
                <div class="flex items-center gap-2">
                  <span :class="['w-3 h-3 rounded-full', color.class.split(' ')[0]]"></span>
                  {{ $t(`tags.colors.${color.value}`) }}
                </div>
              </SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div class="pt-2">
          <Label class="text-sm text-muted-foreground">{{ $t('tags.preview') }}</Label>
          <div class="mt-2">
            <TagBadge :color="formData.color">{{ formData.name || $t('tags.tagPreview') }}</TagBadge>
          </div>
        </div>
      </div>
    </CrudFormDialog>

    <DeleteConfirmDialog v-model:open="deleteDialogOpen" :title="$t('tags.deleteTag')" :item-name="tagToDelete?.name" :is-submitting="isDeleting" @confirm="confirmDelete">
      <p class="text-sm text-muted-foreground">{{ $t('tags.deleteWarning') }}</p>
    </DeleteConfirmDialog>
  </div>
</template>
