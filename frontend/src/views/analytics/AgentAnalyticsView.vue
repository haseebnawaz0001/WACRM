<script setup lang="ts">
import { ref, onMounted, computed, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Skeleton } from '@/components/ui/skeleton'
import { Button } from '@/components/ui/button'
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover'
import { agentAnalyticsService } from '@/services/api'
import { useAuthStore } from '@/stores/auth'
import { useUsersStore } from '@/stores/users'
import { PageHeader, ErrorState, DateRangePicker } from '@/components/shared'
import {
  Command,
  CommandEmpty,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList
} from '@/components/ui/command'
import {
  Clock,
  CheckCircle,
  MessageSquare,
  BarChart3,
  Activity,
  ChevronsUpDown,
  Check,
  Coffee
} from 'lucide-vue-next'
// Centralized Chart.js setup (registered once)
import { Line, Bar, Doughnut, chartColors, barLineOptions, pieOptions } from '@/lib/charts'
import { useDateRange } from '@/composables/useDateRange'
import { formatDate } from '@/composables/useFormatters'
import { unwrapResponse } from '@/lib/api-utils'

interface AgentAnalyticsSummary {
  total_transfers_handled: number
  active_transfers: number
  avg_queue_time_mins: number
  avg_first_response_mins: number
  avg_resolution_mins: number
  response_rate_percent: number
  answered_conversations: number
  awaiting_conversations: number
  transfers_by_source: Record<string, number>
  total_break_time_mins: number
  break_count: number
}

interface AgentPerformanceStats {
  agent_id: string
  agent_name: string
  avg_first_response_mins: number
  avg_resolution_mins: number
  transfers_handled: number
  active_transfers: number
  messages_sent: number
  total_break_time_mins: number
  break_count: number
  is_available: boolean
  current_break_start?: string
}

interface TrendPoint {
  date: string
  transfers_handled: number
  avg_response_mins: number
}

interface AgentAnalyticsResponse {
  summary: AgentAnalyticsSummary
  agent_stats?: AgentPerformanceStats[]
  trend_data: TrendPoint[]
  my_stats?: AgentPerformanceStats
}

const { t } = useI18n()
const authStore = useAuthStore()
const usersStore = useUsersStore()
// Permission-driven (analytics.agents:read), not role-name based — custom
// roles with the right permission should get the same view.
const isAdminOrManager = computed(() => authStore.hasPermission('analytics.agents', 'read'))

const analytics = ref<AgentAnalyticsResponse | null>(null)
const isLoading = ref(true)
const error = ref<string | null>(null)

// Agent filter for admins/managers
interface Agent {
  id: string
  full_name: string
  role: string
}
const agents = ref<Agent[]>([])
const selectedAgentId = ref<string>('all')
const agentComboboxOpen = ref(false)

const selectedAgentName = computed(() => {
  if (selectedAgentId.value === 'all') return t('agentAnalytics.allAgents')
  const agent = agents.value.find(a => a.id === selectedAgentId.value)
  return agent?.full_name || t('agentAnalytics.selectAgent')
})

// Time range filter
const {
  selectedRange,
  customDateRange,
  isDatePickerOpen,
  dateRange,
  formatDateRangeDisplay,
  applyCustomRange: applyCustomRangeBase,
} = useDateRange({ storageKey: 'agent_analytics' })

const formatMinutes = (mins: number): string => {
  if (!mins || mins === 0) return '0m'
  if (mins < 60) return `${Math.round(mins)}m`
  const hours = Math.floor(mins / 60)
  const remainingMins = Math.round(mins % 60)
  return remainingMins > 0 ? `${hours}h ${remainingMins}m` : `${hours}h`
}

const fetchAgents = async () => {
  if (!isAdminOrManager.value) return
  try {
    await usersStore.fetchUsers()
    agents.value = usersStore.users
      .map((u) => ({ id: u.id, full_name: u.full_name, role: u.role?.name || '' }))
  } catch (error) {
    console.error('Failed to load agents:', error)
  }
}

const fetchAnalytics = async () => {
  isLoading.value = true
  error.value = null
  try {
    const { from, to } = dateRange.value
    const params: { from: string; to: string; agent_id?: string } = { from, to }
    if (isAdminOrManager.value && selectedAgentId.value !== 'all') {
      params.agent_id = selectedAgentId.value
    }
    const response = await agentAnalyticsService.getSummary(params)
    analytics.value = unwrapResponse<AgentAnalyticsResponse>(response)
  } catch (err) {
    console.error('Failed to load agent analytics:', err)
    error.value = t('agentAnalytics.errorLoadingAnalytics')
    analytics.value = null
  } finally {
    isLoading.value = false
  }
}

const applyCustomRange = () => {
  applyCustomRangeBase()
  fetchAnalytics()
}

watch(selectedRange, (newValue) => {
  if (newValue !== 'custom') {
    fetchAnalytics()
  }
})

watch(selectedAgentId, () => {
  fetchAnalytics()
})

onMounted(() => {
  fetchAgents()
  fetchAnalytics()
})

// Chart configurations
const trendChartData = computed(() => {
  if (!analytics.value?.trend_data?.length) {
    return {
      labels: [],
      datasets: []
    }
  }

  return {
    labels: analytics.value.trend_data.map(t => formatDate(t.date, 'dayMonth')),
    datasets: [
      {
        label: t('agentAnalytics.transfersHandled'),
        data: analytics.value.trend_data.map(d => d.transfers_handled),
        borderColor: 'rgb(59, 130, 246)',
        backgroundColor: 'rgba(59, 130, 246, 0.1)',
        fill: true,
        tension: 0.3
      }
    ]
  }
})

/**
 * The same chart theme the dashboard uses.
 *
 * These three charts carried their own options, so this page kept Chart.js's
 * defaults where the dashboard had already replaced them: 40px legend slabs,
 * sub-contrast tick labels on the dark surface, and the browser's own tooltip
 * styling. Two chart vocabularies in one product is one too many.
 */
const trendChartOptions = barLineOptions({ singleSeries: true })

const sourceChartData = computed(() => {
  if (!analytics.value?.summary?.transfers_by_source) {
    return {
      labels: [],
      datasets: []
    }
  }

  const sources = analytics.value.summary.transfers_by_source
  const labels = Object.keys(sources).map(s => s.charAt(0).toUpperCase() + s.slice(1))
  const data = Object.values(sources)

  return {
    labels,
    datasets: [
      {
        data,
        backgroundColor: chartColors(labels),
        borderWidth: 0
      }
    ]
  }
})

const sourceChartOptions = pieOptions()

const comparisonChartData = computed(() => {
  if (!analytics.value?.agent_stats?.length) {
    return {
      labels: [],
      datasets: []
    }
  }

  return {
    labels: analytics.value.agent_stats.map(a => a.agent_name || t('common.unknown')),
    datasets: [
      {
        label: t('agentAnalytics.transfersHandled'),
        data: analytics.value.agent_stats.map(a => a.transfers_handled),
        backgroundColor: 'rgba(59, 130, 246, 0.8)'
      },
      {
        label: t('agentAnalytics.messagesSent'),
        data: analytics.value.agent_stats.map(a => a.messages_sent),
        backgroundColor: 'rgba(16, 185, 129, 0.8)'
      }
    ]
  }
})

const comparisonChartOptions = barLineOptions()

// Stats to display based on role (reserved for future use)
const _displayStats = computed(() => {
  if (isAdminOrManager.value) {
    return analytics.value?.summary
  }
  return analytics.value?.my_stats
})
void _displayStats.value // Suppress unused warning
</script>

<template>
  <div class="flex flex-col h-full">
    <PageHeader
      :title="$t('agentAnalytics.title')"
      :description="isAdminOrManager ? $t('agentAnalytics.subtitle') : $t('agentAnalytics.myMetrics')"
      :icon="BarChart3"
    >
      <template #actions>
        <!-- Agent Filter (Admin/Manager only) -->
        <div v-if="isAdminOrManager" class="flex items-center gap-2">
          <Popover v-model:open="agentComboboxOpen">
            <PopoverTrigger as-child>
              <Button variant="outline" size="sm" role="combobox" :aria-expanded="agentComboboxOpen" class="w-[200px] justify-between">
                <span class="truncate">{{ selectedAgentName }}</span>
                <ChevronsUpDown class="ms-2 h-4 w-4 shrink-0 opacity-50" />
              </Button>
            </PopoverTrigger>
            <PopoverContent class="w-[200px] p-0">
              <Command>
                <CommandInput :placeholder="$t('agentAnalytics.searchAgent')" />
                <CommandList>
                  <CommandEmpty>{{ $t('agentAnalytics.noAgentFound') }}</CommandEmpty>
                  <CommandGroup>
                    <CommandItem
                      value="all"
                      @select="() => { selectedAgentId = 'all'; agentComboboxOpen = false }"
                    >
                      <Check :class="['me-2 h-4 w-4', selectedAgentId === 'all' ? 'opacity-100' : 'opacity-0']" />
                      {{ $t('agentAnalytics.allAgents') }}
                    </CommandItem>
                    <CommandItem
                      v-for="agent in agents"
                      :key="agent.id"
                      :value="agent.full_name"
                      @select="() => { selectedAgentId = agent.id; agentComboboxOpen = false }"
                    >
                      <Check :class="['me-2 h-4 w-4', selectedAgentId === agent.id ? 'opacity-100' : 'opacity-0']" />
                      {{ agent.full_name }}
                    </CommandItem>
                  </CommandGroup>
                </CommandList>
              </Command>
            </PopoverContent>
          </Popover>
        </div>

        <!-- Time Range Filter -->
        <div class="flex items-center gap-2">
          <DateRangePicker
            v-model:selected-range="selectedRange"
            v-model:custom-date-range="customDateRange"
            v-model:is-date-picker-open="isDatePickerOpen"
            :format-date-range-display="formatDateRangeDisplay"
            @apply-custom="applyCustomRange"
          />
        </div>
      </template>
    </PageHeader>

    <!-- Content -->
    <ScrollArea class="flex-1">
      <div class="p-6 space-y-6">
        <!-- Error State -->
        <ErrorState
          v-if="error && !isLoading"
          :title="$t('common.loadErrorTitle')"
          :description="error"
          :retry-label="$t('common.retry')"
          @retry="fetchAnalytics"
        />

        <!-- Stats Cards -->
        <div v-if="!error" class="grid gap-4 md:grid-cols-2 lg:grid-cols-5">
          <template v-if="isLoading">
            <div v-for="i in 5" :key="i" class="rounded-lg border border-white/[0.08] bg-white/[0.02] p-6 light:bg-white light:border-gray-200">
              <div class="flex flex-row items-center justify-between space-y-0 pb-2">
                <Skeleton class="h-4 w-24 bg-white/[0.08] light:bg-gray-200" />
                <Skeleton class="h-10 w-10 rounded-lg bg-white/[0.08] light:bg-gray-200" />
              </div>
              <div class="pt-2">
                <Skeleton class="h-8 w-20 mb-2 bg-white/[0.08] light:bg-gray-200" />
                <Skeleton class="h-3 w-32 bg-white/[0.08] light:bg-gray-200" />
              </div>
            </div>
          </template>
          <template v-else-if="analytics">
            <!-- Transfers Handled -->
            <div class="card-depth rounded-lg border border-white/[0.08] bg-white/[0.04] p-6 light:bg-white light:border-gray-200">
              <div class="flex flex-row items-center justify-between space-y-0 pb-2">
                <span class="text-sm font-medium text-white/50 light:text-gray-500">{{ $t('agentAnalytics.transfersHandled') }}</span>
                <div class="h-10 w-10 rounded-lg bg-emerald-500/20 flex items-center justify-center">
                  <CheckCircle class="h-5 w-5 text-emerald-400" />
                </div>
              </div>
              <div class="pt-2">
                <div class="text-3xl font-bold text-white light:text-gray-900">
                  {{ selectedAgentId === 'all'
                    ? (analytics.summary?.total_transfers_handled ?? 0)
                    : (analytics.my_stats?.transfers_handled ?? 0) }}
                </div>
                <p class="text-xs text-white/50 light:text-gray-500 mt-1">{{ $t('agentAnalytics.completedConversations') }}</p>
              </div>
            </div>

            <!-- Active Conversations -->
            <div class="card-depth rounded-lg border border-white/[0.08] bg-white/[0.04] p-6 light:bg-white light:border-gray-200">
              <div class="flex flex-row items-center justify-between space-y-0 pb-2">
                <span class="text-sm font-medium text-white/50 light:text-gray-500">{{ $t('agentAnalytics.activeConversations') }}</span>
                <div class="h-10 w-10 rounded-lg bg-blue-500/20 flex items-center justify-center">
                  <Activity class="h-5 w-5 text-blue-400" />
                </div>
              </div>
              <div class="pt-2">
                <div class="text-3xl font-bold text-white light:text-gray-900">
                  {{ selectedAgentId === 'all'
                    ? (analytics.summary?.active_transfers ?? 0)
                    : (analytics.my_stats?.active_transfers ?? 0) }}
                </div>
                <p class="text-xs text-white/50 light:text-gray-500 mt-1">{{ $t('agentAnalytics.currentlyInProgress') }}</p>
              </div>
            </div>

            <!-- Avg Resolution Time -->
            <div class="card-depth rounded-lg border border-white/[0.08] bg-white/[0.04] p-6 light:bg-white light:border-gray-200">
              <div class="flex flex-row items-center justify-between space-y-0 pb-2">
                <span class="text-sm font-medium text-white/50 light:text-gray-500">{{ $t('agentAnalytics.avgResolutionTime') }}</span>
                <div class="h-10 w-10 rounded-lg bg-orange-500/20 flex items-center justify-center">
                  <Clock class="h-5 w-5 text-orange-400" />
                </div>
              </div>
              <div class="pt-2">
                <div class="text-3xl font-bold text-white light:text-gray-900">
                  {{ formatMinutes(selectedAgentId === 'all'
                    ? (analytics.summary?.avg_resolution_mins ?? 0)
                    : (analytics.my_stats?.avg_resolution_mins ?? 0)) }}
                </div>
                <p class="text-xs text-white/50 light:text-gray-500 mt-1">{{ $t('agentAnalytics.timeToResolve') }}</p>
              </div>
            </div>

            <!--
              Response rate, which is the question the response *times* beside
              it cannot answer: a conversation nobody ever replied to drops out
              of an average, so the worst outcome there improves the number.
              Whole-organisation only — per agent, the denominator would have
              to decide which unanswered conversations were whose, and any
              answer to that is an argument rather than a measurement.
            -->
            <div v-if="isAdminOrManager && selectedAgentId === 'all'" class="card-depth rounded-lg border border-white/[0.08] bg-white/[0.04] p-6 light:bg-white light:border-gray-200">
              <div class="flex flex-row items-center justify-between space-y-0 pb-2">
                <span class="text-sm font-medium text-white/50 light:text-gray-500">{{ $t('agentAnalytics.responseRate') }}</span>
                <div class="h-10 w-10 rounded-lg bg-emerald-500/20 flex items-center justify-center">
                  <MessageSquare class="h-5 w-5 text-emerald-400" />
                </div>
              </div>
              <div class="pt-2">
                <div class="text-3xl font-bold text-white light:text-gray-900">
                  {{ (analytics.summary?.response_rate_percent ?? 0).toFixed(0) }}%
                </div>
                <p class="text-xs text-white/50 light:text-gray-500 mt-1">
                  {{ (analytics.summary?.awaiting_conversations ?? 0) > 0
                    ? $t('agentAnalytics.awaitingCount', { count: analytics.summary?.awaiting_conversations ?? 0 })
                    : $t('agentAnalytics.everyoneAnswered') }}
                </p>
              </div>
            </div>

            <!-- Messages Sent (for specific agent) or Queue Time (for all agents) -->
            <div v-if="isAdminOrManager && selectedAgentId === 'all'" class="card-depth rounded-lg border border-white/[0.08] bg-white/[0.04] p-6 light:bg-white light:border-gray-200">
              <div class="flex flex-row items-center justify-between space-y-0 pb-2">
                <span class="text-sm font-medium text-white/50 light:text-gray-500">{{ $t('agentAnalytics.avgQueueTime') }}</span>
                <div class="h-10 w-10 rounded-lg bg-purple-500/20 flex items-center justify-center">
                  <Clock class="h-5 w-5 text-purple-400" />
                </div>
              </div>
              <div class="pt-2">
                <div class="text-3xl font-bold text-white light:text-gray-900">
                  {{ formatMinutes(analytics.summary?.avg_queue_time_mins || 0) }}
                </div>
                <p class="text-xs text-white/50 light:text-gray-500 mt-1">{{ $t('agentAnalytics.waitBeforeAssignment') }}</p>
              </div>
            </div>
            <div v-else class="card-depth rounded-lg border border-white/[0.08] bg-white/[0.04] p-6 light:bg-white light:border-gray-200">
              <div class="flex flex-row items-center justify-between space-y-0 pb-2">
                <span class="text-sm font-medium text-white/50 light:text-gray-500">{{ $t('agentAnalytics.messagesSent') }}</span>
                <div class="h-10 w-10 rounded-lg bg-purple-500/20 flex items-center justify-center">
                  <MessageSquare class="h-5 w-5 text-purple-400" />
                </div>
              </div>
              <div class="pt-2">
                <div class="text-3xl font-bold text-white light:text-gray-900">
                  {{ analytics.my_stats?.messages_sent || 0 }}
                </div>
                <p class="text-xs text-white/50 light:text-gray-500 mt-1">{{ $t('agentAnalytics.outgoingMessages') }}</p>
              </div>
            </div>

            <!-- Break Time -->
            <div class="card-depth rounded-lg border border-white/[0.08] bg-white/[0.04] p-6 light:bg-white light:border-gray-200">
              <div class="flex flex-row items-center justify-between space-y-0 pb-2">
                <span class="text-sm font-medium text-white/50 light:text-gray-500">{{ $t('agentAnalytics.breakTime') }}</span>
                <div class="h-10 w-10 rounded-lg bg-amber-500/20 flex items-center justify-center">
                  <Coffee class="h-5 w-5 text-amber-400" />
                </div>
              </div>
              <div class="pt-2">
                <div class="text-3xl font-bold text-white light:text-gray-900">
                  {{ formatMinutes(analytics.my_stats?.total_break_time_mins ?? analytics.summary?.total_break_time_mins ?? 0) }}
                </div>
                <p class="text-xs text-white/50 light:text-gray-500 mt-1">
                  {{ $t('agentAnalytics.breaksTaken', { count: analytics.my_stats?.break_count ?? analytics.summary?.break_count ?? 0 }) }}
                </p>
              </div>
            </div>
          </template>
        </div>

        <!-- Charts Row -->
        <div v-if="!error" class="grid gap-4 md:grid-cols-2">
          <!-- Trend Chart -->
          <Card>
            <CardHeader>
              <CardTitle>{{ $t('agentAnalytics.transferTrends') }}</CardTitle>
              <CardDescription>{{ $t('agentAnalytics.transfersOverTime') }}</CardDescription>
            </CardHeader>
            <CardContent>
              <div class="h-64">
                <template v-if="isLoading">
                  <Skeleton class="h-full w-full" />
                </template>
                <template v-else-if="trendChartData.labels.length > 0">
                  <Line :data="trendChartData" :options="trendChartOptions" />
                </template>
                <template v-else>
                  <div class="h-full flex items-center justify-center text-muted-foreground">
                    {{ $t('agentAnalytics.noDataAvailable') }}
                  </div>
                </template>
              </div>
            </CardContent>
          </Card>

          <!-- Source Distribution -->
          <Card>
            <CardHeader>
              <CardTitle>{{ $t('agentAnalytics.conversationSources') }}</CardTitle>
              <CardDescription>{{ $t('agentAnalytics.howConversationsInitiated') }}</CardDescription>
            </CardHeader>
            <CardContent>
              <div class="h-64">
                <template v-if="isLoading">
                  <Skeleton class="h-full w-full" />
                </template>
                <template v-else-if="sourceChartData.labels.length > 0">
                  <Doughnut :data="sourceChartData" :options="sourceChartOptions" />
                </template>
                <template v-else>
                  <div class="h-full flex items-center justify-center text-muted-foreground">
                    {{ $t('agentAnalytics.noDataAvailable') }}
                  </div>
                </template>
              </div>
            </CardContent>
          </Card>
        </div>

        <!-- Agent Comparison (Admin/Manager only, when viewing all agents) -->
        <template v-if="!error && isAdminOrManager && selectedAgentId === 'all'">
          <Card>
            <CardHeader>
              <CardTitle>{{ $t('agentAnalytics.agentComparison') }}</CardTitle>
              <CardDescription>{{ $t('agentAnalytics.performanceComparison') }}</CardDescription>
            </CardHeader>
            <CardContent>
              <div class="h-64">
                <template v-if="isLoading">
                  <Skeleton class="h-full w-full" />
                </template>
                <template v-else-if="comparisonChartData.labels.length > 0">
                  <Bar :data="comparisonChartData" :options="comparisonChartOptions" />
                </template>
                <template v-else>
                  <div class="h-full flex items-center justify-center text-muted-foreground">
                    {{ $t('agentAnalytics.noAgentsFound') }}
                  </div>
                </template>
              </div>
            </CardContent>
          </Card>
        </template>
      </div>
    </ScrollArea>
  </div>
</template>
