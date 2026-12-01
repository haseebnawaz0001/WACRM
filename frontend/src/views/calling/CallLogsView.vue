<script setup lang="ts">
import { ref, computed, onMounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useCallingStore } from '@/stores/calling'
import { accountsService, callLogsService, ivrFlowsService, type CallLog, type CallTransfer, type IVRFlow } from '@/services/api'
import { Card, CardContent } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription } from '@/components/ui/dialog'
import { Phone, PhoneCall, PhoneIncoming, PhoneOutgoing, PhoneOff, PhoneMissed, Clock, RefreshCw, Mic, User, Monitor, Headphones, ArrowRightLeft } from 'lucide-vue-next'
import DataTable from '@/components/shared/DataTable.vue'
import type { Column } from '@/components/shared/types'
import SearchInput from '@/components/shared/SearchInput.vue'
import { ErrorState, PageHeader } from '@/components/shared'
import IVRPathTree from '@/components/calling/IVRPathTree.vue'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { toast } from 'vue-sonner'
import { getErrorMessage } from '@/lib/api-utils'
import { useListViewState, jsonFilterCodec } from '@/composables/useListViewState'

const { t } = useI18n()
const store = useCallingStore()

// Filters, page and phone search live in the URL, and each load supersedes
// the one before it (review FED-01, FE-03).
interface CallLogFilter {
  status?: string
  account?: string
  direction?: string
  ivr_flow_id?: string
}

const {
  search: phoneSearch,
  page: currentPage,
  setPage: handlePageChange,
  pageSize,
  filter,
  items: callLogs,
  total: callLogsTotal,
  isLoading: callLogsLoading,
  error: loadFailed,
  reload: fetchLogs
} = useListViewState<CallLogFilter, CallLog>({
  pageSize: 20,
  ...jsonFilterCodec<CallLogFilter>(),
  fetch: async (q) => {
    const f = q.filter ?? {}
    const response = await callLogsService.list({
      ...f,
      phone: q.search || undefined,
      page: q.page,
      limit: q.limit
    })
    const data = response.data as any
    return {
      items: data.data?.call_logs ?? data.call_logs ?? [],
      total: data.data?.total ?? data.total ?? 0
    }
  }
})

const error = computed(() => (loadFailed.value ? t('calling.errorLoadingCallLogs') : null))

/** One dropdown's value, bridged to the URL filter ('all' means unset). */
function filterField(name: keyof CallLogFilter) {
  return computed<string>({
    get: () => filter.value?.[name] ?? 'all',
    set: (value) => {
      const next: CallLogFilter = { ...(filter.value ?? {}) }
      if (value && value !== 'all') next[name] = value
      else delete next[name]
      filter.value = Object.keys(next).length ? next : null
    }
  })
}

const statusFilter = filterField('status')
const accountFilter = filterField('account')
const directionFilter = filterField('direction')
const ivrFlowFilter = filterField('ivr_flow_id')

const accounts = ref<{ name: string }[]>([])
const ivrFlows = ref<IVRFlow[]>([])

// Detail dialog
const showDetail = ref(false)
const selectedLog = ref<CallLog | null>(null)

// The call outcome (plan 10, 4.4). The telephony records that a call was
// answered for forty seconds; it cannot record what the call was about or what
// happens next, which is the part anybody reads a week later.
const outcome = ref({ disposition: '', notes: '', follow_up: false, follow_up_note: '' })
const savingOutcome = ref(false)
const DISPOSITIONS = ['answered', 'no_answer', 'voicemail', 'wrong_number', 'call_back', 'resolved', 'not_resolved']

async function saveOutcome() {
  if (!selectedLog.value) return
  savingOutcome.value = true
  try {
    await callLogsService.recordOutcome(selectedLog.value.id, {
      disposition: outcome.value.disposition,
      notes: outcome.value.notes,
      follow_up: outcome.value.follow_up,
      follow_up_note: outcome.value.follow_up_note || undefined
    })
    selectedLog.value.disposition = outcome.value.disposition
    selectedLog.value.notes = outcome.value.notes
    toast.success(t('calling.outcomeSaved'))
    outcome.value.follow_up = false
    outcome.value.follow_up_note = ''
  } catch (e) {
    toast.error(getErrorMessage(e, t('calling.outcomeFailed')))
  } finally {
    savingOutcome.value = false
  }
}
const selectedTransfers = ref<CallTransfer[]>([])
const recordingURL = ref<string | null>(null)
const recordingLoading = ref(false)

const statusOptions = [
  { value: 'all', label: t('calling.allStatuses') },
  { value: 'completed', label: t('calling.completed') },
  { value: 'missed', label: t('calling.missed') },
  { value: 'ringing', label: t('calling.ringing') },
  { value: 'answered', label: t('calling.answered') },
  { value: 'rejected', label: t('calling.rejected') },
  { value: 'failed', label: t('calling.failed') },
  { value: 'transferring', label: t('calling.transferring') },
  { value: 'initiating', label: t('calling.initiating') }
]

const columns = computed<Column<CallLog>[]>(() => [
  { key: 'caller', label: t('calling.caller') },
  { key: 'direction', label: t('calling.direction') },
  { key: 'status', label: t('calling.status') },
  { key: 'duration', label: t('calling.duration') },
  { key: 'agent', label: t('calling.agent') },
  { key: 'disconnected_by', label: t('calling.disconnectedBy') },
  { key: 'ivr_flow', label: t('calling.ivrFlow') },
  { key: 'whatsapp_account', label: t('calling.account') },
  { key: 'started_at', label: t('calling.time') },
])

async function viewDetail(log: CallLog) {
  selectedLog.value = log
  outcome.value = {
    disposition: log.disposition || '',
    notes: log.notes || '',
    follow_up: false,
    follow_up_note: ''
  }
  selectedTransfers.value = []
  showDetail.value = true
  recordingURL.value = null

  // Fetch full call log detail (includes transfers)
  try {
    const res = await callLogsService.get(log.id)
    const data = (res.data as any).data ?? res.data
    if (data.call_log) {
      selectedLog.value = data.call_log
    }
    if (data.transfers) {
      selectedTransfers.value = data.transfers
    }
  } catch {
    // Fall back to list data
  }

  // Fetch recording URL if recording exists
  if (log.recording_s3_key) {
    recordingLoading.value = true
    callLogsService.getRecordingURL(log.id)
      .then(res => {
        const data = (res.data as any).data ?? res.data
        recordingURL.value = data.url
      })
      .catch(() => {
        recordingURL.value = null
      })
      .finally(() => {
        recordingLoading.value = false
      })
  }
}

function formatDuration(seconds: number): string {
  if (!seconds) return '-'
  const m = Math.floor(seconds / 60)
  const s = seconds % 60
  return m > 0 ? `${m}m ${s}s` : `${s}s`
}

function formatDate(dateStr?: string): string {
  if (!dateStr) return '-'
  // The written form the rest of the product uses. toLocaleString() gives
  // "9/16/2026, 4:53:03 PM" — a different date format from every other table,
  // and seconds nobody reads in a list.
  return new Date(dateStr).toLocaleString(undefined, {
    year: 'numeric', month: 'short', day: 'numeric',
    hour: 'numeric', minute: '2-digit'
  })
}

/**
 * Colour marks the calls that went wrong, not the ones that went right.
 *
 * A call log is almost all completed calls — nine of the eleven on the first
 * screen — and every one of them was wearing the accent. When the ordinary
 * outcome is the coloured one, the colour stops meaning anything and the two
 * rows that need attention are the hardest to find. Completed is now quiet;
 * missed and failed are what the eye lands on.
 */
function statusVariant(status: string): 'default' | 'secondary' | 'destructive' | 'outline' {
  switch (status) {
    case 'completed': return 'outline'
    case 'answered': return 'outline'
    case 'accepted': return 'outline'
    case 'ringing': return 'secondary'
    case 'initiating': return 'secondary'
    case 'transferring': return 'secondary'
    case 'missed': return 'secondary'
    case 'rejected': return 'destructive'
    case 'failed': return 'destructive'
    default: return 'secondary'
  }
}

function disconnectedByIcon(value: string) {
  switch (value) {
    case 'client': return User
    case 'agent': return Headphones
    case 'system': return Monitor
    default: return null
  }
}

/**
 * Who hung up is a fact, not a verdict.
 *
 * "System" was rendered in the accent, which read as a good outcome next to a
 * neutral "Client" and "Agent" — three peers, one of them coloured for no
 * reason anybody could name.
 */
function disconnectedByVariant(value: string): 'default' | 'secondary' | 'outline' {
  switch (value) {
    case 'client': return 'outline'
    case 'agent': return 'outline'
    case 'system': return 'outline'
    default: return 'outline'
  }
}

function statusIcon(status: string) {
  switch (status) {
    case 'completed':
    case 'answered':
    case 'accepted':
      return Phone
    case 'missed':
      return PhoneMissed
    case 'ringing':
    case 'initiating':
      return Clock
    case 'transferring':
      return PhoneOutgoing
    default:
      return PhoneOff
  }
}

onMounted(async () => {
  try {
    const res = await accountsService.list()
    const data = res.data as any
    accounts.value = data.data?.accounts ?? data.accounts ?? []
  } catch {
    // Ignore
  }
  try {
    const res = await ivrFlowsService.list()
    const data = res.data as any
    ivrFlows.value = data.data?.ivr_flows ?? data.ivr_flows ?? []
  } catch {
    // Ignore
  }
})

// The calling store reloads its own copy when a call ends; follow it so the
// list stays live without losing this page's filters.
watch(() => store.callLogs, () => void fetchLogs())
</script>

<template>
  <div class="flex h-full flex-col">
    <PageHeader :title="t('calling.callLogs')" :description="t('calling.callLogsDesc')" :icon="PhoneCall">
      <template #actions>
        <Button variant="outline" size="sm" @click="fetchLogs">
          <RefreshCw class="h-4 w-4 mr-2" />
          {{ t('common.refresh') }}
        </Button>
      </template>
    </PageHeader>
    <div class="min-h-0 flex-1 space-y-6 overflow-y-auto p-4 md:p-6">
      <!-- Error State -->
      <ErrorState
        v-if="error && !callLogsLoading"
        :title="$t('common.loadErrorTitle')"
        :description="error"
        :retry-label="$t('common.retry')"
        @retry="fetchLogs"
      />

      <!-- Filters -->
      <Card v-if="!error">
        <CardContent class="pt-6">
          <div class="flex gap-4 flex-wrap items-center">
            <SearchInput v-model="phoneSearch" :placeholder="t('calling.searchByPhone')" class="w-48" />
            <Select v-model="statusFilter">
              <SelectTrigger class="w-48" :aria-label="$t('calling.filterByStatus')">
                <SelectValue :placeholder="t('calling.filterByStatus')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem v-for="opt in statusOptions" :key="opt.value" :value="opt.value">
                  {{ opt.label }}
                </SelectItem>
              </SelectContent>
            </Select>

            <Select v-model="directionFilter">
              <SelectTrigger class="w-48" :aria-label="$t('calling.filterByDirection')">
                <SelectValue :placeholder="t('calling.filterByDirection')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">{{ t('calling.allDirections') }}</SelectItem>
                <SelectItem value="incoming">{{ t('calling.incoming') }}</SelectItem>
                <SelectItem value="outgoing">{{ t('calling.outgoing') }}</SelectItem>
              </SelectContent>
            </Select>

            <Select v-model="ivrFlowFilter">
              <SelectTrigger class="w-48" :aria-label="$t('calling.filterByIVRFlow')">
                <SelectValue :placeholder="t('calling.filterByIVRFlow')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">{{ t('calling.allIVRFlows') }}</SelectItem>
                <SelectItem v-for="flow in ivrFlows" :key="flow.id" :value="flow.id">
                  {{ flow.name }}
                </SelectItem>
              </SelectContent>
            </Select>

            <Select v-model="accountFilter">
              <SelectTrigger class="w-48" :aria-label="$t('calling.filterByAccount')">
                <SelectValue :placeholder="t('calling.filterByAccount')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="all">{{ t('calling.allAccounts') }}</SelectItem>
                <SelectItem v-for="acc in accounts" :key="acc.name" :value="acc.name">
                  {{ acc.name }}
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
        </CardContent>
      </Card>

      <!-- Table -->
      <Card v-if="!error">
        <CardContent class="pt-6">
          <DataTable
            :items="callLogs"
            :columns="columns"
            :is-loading="callLogsLoading"
            :empty-icon="Phone"
            :empty-title="t('calling.noCallLogs')"
            server-pagination
            :current-page="currentPage"
            :total-items="callLogsTotal"
            :page-size="pageSize"
            item-name="call logs"
            max-height="calc(100vh - 320px)"
            @page-change="handlePageChange"
          >
            <template #cell-caller="{ item: log }">
              <div class="cursor-pointer" @click="viewDetail(log)">
                <p class="font-medium">{{ log.contact?.profile_name || log.caller_phone }}</p>
                <p v-if="log.contact?.profile_name" class="text-sm text-muted-foreground">{{ log.caller_phone }}</p>
              </div>
            </template>
            <template #cell-direction="{ item: log }">
              <span class="inline-flex items-center gap-1.5 text-muted-foreground">
                <PhoneIncoming v-if="log.direction === 'incoming'" class="h-3.5 w-3.5" />
                <PhoneOutgoing v-else class="h-3.5 w-3.5" />
                {{ t(`calling.${log.direction}`) }}
              </span>
            </template>
            <template #cell-status="{ item: log }">
              <Badge :variant="statusVariant(log.status)">
                <component :is="statusIcon(log.status)" class="h-3 w-3 mr-1" />
                {{ t(`calling.${log.status}`) }}
              </Badge>
            </template>
            <template #cell-duration="{ item: log }">
              <span class="inline-flex items-center gap-1.5">
                {{ formatDuration(log.duration) }}
                <Mic v-if="log.recording_s3_key" class="h-3.5 w-3.5 text-muted-foreground" :title="t('calling.recording')" />
              </span>
            </template>
            <template #cell-agent="{ item: log }">
              <span v-if="log.agent" class="text-sm">{{ log.agent.full_name }}</span>
              <span v-else class="text-muted-foreground">-</span>
            </template>
            <template #cell-disconnected_by="{ item: log }">
              <Badge v-if="log.disconnected_by" :variant="disconnectedByVariant(log.disconnected_by)">
                <component :is="disconnectedByIcon(log.disconnected_by)" class="h-3 w-3 mr-1" />
                {{ t(`calling.disconnectedBy${log.disconnected_by.charAt(0).toUpperCase() + log.disconnected_by.slice(1)}`) }}
              </Badge>
              <span v-else class="text-muted-foreground">-</span>
            </template>
            <template #cell-ivr_flow="{ item: log }">
              {{ log.ivr_flow?.name || '-' }}
            </template>
            <template #cell-whatsapp_account="{ item: log }">
              {{ log.whatsapp_account }}
            </template>
            <template #cell-started_at="{ item: log }">
              {{ formatDate(log.started_at || log.created_at) }}
            </template>
          </DataTable>
        </CardContent>
      </Card>

      <!-- Detail Dialog -->
      <Dialog v-model:open="showDetail">
        <DialogContent class="max-w-lg">
          <DialogHeader>
            <DialogTitle>{{ t('calling.callDetail') }}</DialogTitle>
            <DialogDescription>
              {{ selectedLog?.contact?.profile_name || selectedLog?.caller_phone }}
            </DialogDescription>
          </DialogHeader>
          <div v-if="selectedLog" class="space-y-4">
            <div class="grid grid-cols-2 gap-4 text-sm">
              <div>
                <p class="text-muted-foreground">{{ t('calling.caller') }}</p>
                <p class="font-medium">{{ selectedLog.caller_phone }}</p>
              </div>
              <div>
                <p class="text-muted-foreground">{{ t('calling.direction') }}</p>
                <p class="font-medium inline-flex items-center gap-1.5">
                  <PhoneIncoming v-if="selectedLog.direction === 'incoming'" class="h-3.5 w-3.5" />
                  <PhoneOutgoing v-else class="h-3.5 w-3.5" />
                  {{ t(`calling.${selectedLog.direction}`) }}
                </p>
              </div>
              <div>
                <p class="text-muted-foreground">{{ t('calling.status') }}</p>
                <Badge :variant="statusVariant(selectedLog.status)">
                  {{ t(`calling.${selectedLog.status}`) }}
                </Badge>
              </div>
              <div>
                <p class="text-muted-foreground">{{ t('calling.duration') }}</p>
                <p class="font-medium">{{ formatDuration(selectedLog.duration) }}</p>
              </div>
              <div>
                <p class="text-muted-foreground">{{ t('calling.account') }}</p>
                <p class="font-medium">{{ selectedLog.whatsapp_account }}</p>
              </div>
              <div>
                <p class="text-muted-foreground">{{ t('calling.startedAt') }}</p>
                <p class="font-medium">{{ formatDate(selectedLog.started_at) }}</p>
              </div>
              <div>
                <p class="text-muted-foreground">{{ t('calling.endedAt') }}</p>
                <p class="font-medium">{{ formatDate(selectedLog.ended_at) }}</p>
              </div>
              <div v-if="selectedLog.disconnected_by">
                <p class="text-muted-foreground">{{ t('calling.disconnectedBy') }}</p>
                <Badge :variant="disconnectedByVariant(selectedLog.disconnected_by)">
                  <component :is="disconnectedByIcon(selectedLog.disconnected_by)" class="h-3 w-3 mr-1" />
                  {{ t(`calling.disconnectedBy${selectedLog.disconnected_by.charAt(0).toUpperCase() + selectedLog.disconnected_by.slice(1)}`) }}
                </Badge>
              </div>
              <div v-if="selectedLog.agent">
                <p class="text-muted-foreground">{{ t('calling.pickedBy') }}</p>
                <p class="font-medium inline-flex items-center gap-1.5">
                  <Headphones class="h-3.5 w-3.5" />
                  {{ selectedLog.agent.full_name }}
                </p>
              </div>
            </div>

            <div v-if="selectedTransfers.length > 0" class="space-y-2">
              <p class="text-sm text-muted-foreground flex items-center gap-1.5">
                <ArrowRightLeft class="h-3.5 w-3.5" />
                {{ t('calling.transferHistory') }}
              </p>
              <div class="space-y-2">
                <div
                  v-for="transfer in selectedTransfers"
                  :key="transfer.id"
                  class="border rounded-lg p-3 text-sm space-y-1"
                >
                  <div class="flex items-center justify-between">
                    <Badge :variant="transfer.status === 'connected' || transfer.status === 'completed' ? 'default' : 'secondary'">
                      {{ transfer.status }}
                    </Badge>
                    <span class="text-xs text-muted-foreground">{{ formatDate(transfer.transferred_at) }}</span>
                  </div>
                  <div v-if="transfer.team" class="text-muted-foreground">
                    {{ t('calling.team') }}: <span class="text-foreground font-medium">{{ transfer.team.name }}</span>
                  </div>
                  <div v-if="transfer.initiating_agent" class="text-muted-foreground">
                    {{ t('calling.transferredBy') }}: <span class="text-foreground font-medium">{{ transfer.initiating_agent.full_name }}</span>
                  </div>
                  <div v-if="transfer.agent" class="text-muted-foreground">
                    {{ t('calling.pickedBy') }}: <span class="text-foreground font-medium">{{ transfer.agent.full_name }}</span>
                  </div>
                </div>
              </div>
            </div>

            <div v-if="selectedLog.ivr_flow">
              <p class="text-sm text-muted-foreground mb-1">{{ t('calling.ivrFlow') }}</p>
              <p class="font-medium">{{ selectedLog.ivr_flow.name }}</p>
            </div>

            <div v-if="selectedLog.ivr_path?.steps?.length">
              <p class="text-sm text-muted-foreground mb-3">{{ t('calling.ivrPath') }}</p>
              <IVRPathTree :steps="selectedLog.ivr_path.steps" />
            </div>

            <div v-if="selectedLog.recording_s3_key" class="space-y-2">
              <p class="text-sm text-muted-foreground">{{ t('calling.recording') }}</p>
              <div v-if="recordingLoading" class="flex items-center gap-2 text-sm text-muted-foreground">
                <div class="animate-spin rounded-full h-4 w-4 border-b-2 border-primary" />
                {{ t('common.loading') }}
              </div>
              <audio
                v-else-if="recordingURL"
                :src="recordingURL"
                controls
                preload="none"
                class="w-full"
              />
              <p v-if="selectedLog.recording_duration" class="text-xs text-muted-foreground">
                {{ formatDuration(selectedLog.recording_duration) }}
              </p>
            </div>

            <div v-if="selectedLog.error_message">
              <p class="text-sm text-muted-foreground mb-1">{{ t('calling.error') }}</p>
              <p class="text-sm text-destructive">{{ selectedLog.error_message }}</p>
            </div>

            <div class="space-y-3 border-t pt-4">
              <p class="text-sm font-medium">{{ t('calling.outcome') }}</p>
              <div class="flex flex-wrap gap-1.5">
                <Button
                  v-for="option in DISPOSITIONS"
                  :key="option"
                  :variant="outcome.disposition === option ? 'secondary' : 'outline'"
                  size="sm"
                  class="h-7 text-xs"
                  @click="outcome.disposition = option"
                >
                  {{ t(`calling.disposition.${option}`) }}
                </Button>
              </div>
              <Textarea
                v-model="outcome.notes"
                :rows="3"
                :placeholder="t('calling.outcomeNotesPlaceholder')"
              />
              <label class="flex items-center gap-2 text-sm">
                <input v-model="outcome.follow_up" type="checkbox" class="h-3.5 w-3.5" />
                {{ t('calling.createFollowUp') }}
              </label>
              <Input
                v-if="outcome.follow_up"
                v-model="outcome.follow_up_note"
                :placeholder="t('calling.followUpPlaceholder')"
              />
              <div class="flex justify-end">
                <Button size="sm" :disabled="savingOutcome || !outcome.disposition" @click="saveOutcome">
                  {{ t('common.save') }}
                </Button>
              </div>
            </div>
          </div>
        </DialogContent>
      </Dialog>
    </div>
  </div>
</template>
