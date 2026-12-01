<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useI18n, I18nT } from 'vue-i18n'
import type { ChatNode } from '@/services/api'
import { useTeamsStore } from '@/stores/teams'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Button } from '@/components/ui/button'
import { Switch } from '@/components/ui/switch'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Textarea } from '@/components/ui/textarea'
import { Trash2, Plus } from 'lucide-vue-next'
import { automationsService, contactFieldsService, segmentsService, type ContactField, type Segment } from '@/services/api'
import CrmActionList from '@/components/crmactions/CrmActionList.vue'
import type { CrmActionSpec } from '@/components/crmactions/schema'
import { unwrapResponse } from '@/lib/api-utils'

const props = defineProps<{
  node: ChatNode
  currentFlowId?: string
  availableFlows?: { id: string; name: string }[]
}>()

const emit = defineEmits<{
  'update:node': [node: ChatNode]
  'delete': []
}>()

const { t, te } = useI18n()
const teamsStore = useTeamsStore()
if (teamsStore.teams.length === 0) teamsStore.fetchTeams()

const config = computed(() => props.node.config || {})

function updateConfig(key: string, value: any) {
  emit('update:node', {
    ...props.node,
    config: { ...props.node.config, [key]: value },
  })
}

function updateLabel(label: string) {
  emit('update:node', { ...props.node, label })
}

// "Text" in the palette covers both v2 `message` (fire-and-forget) and
// v2 `prompt` (blocking + validating). The author chooses by picking an
// expected response type — anything other than "none" flips the node to
// `prompt` under the hood and exposes validation + store_as fields.
const isTextNode = computed(() => props.node.type === 'message' || props.node.type === 'prompt')

const expectedResponse = computed<string>(() => {
  if (props.node.type === 'message') return 'none'
  return (props.node.config?.input_type as string) || 'text'
})

function setExpectedResponse(value: string) {
  if (value === 'none') {
    // Drop prompt-only fields, switch type back to message.
    const { input_type: _unused, validation_regex: _r, validation_error: _e, store_as: _s, max_retries: _m, body, ...rest } = props.node.config || {}
    void _unused; void _r; void _e; void _s; void _m
    emit('update:node', {
      ...props.node,
      type: 'message',
      config: {
        ...rest,
        // The text in the message body lived under either `body` (prompt
        // shape) or `message` (message shape) depending on history —
        // collapse to `message` for fire-and-forget.
        message: body || props.node.config?.message || '',
      },
    })
    return
  }
  // Switch to prompt and remember the response variant.
  const { message, ...rest } = props.node.config || {}
  emit('update:node', {
    ...props.node,
    type: 'prompt',
    config: {
      ...rest,
      body: rest.body || message || '',
      input_type: value,
    },
  })
}

const textBodyValue = computed(() => {
  if (props.node.type === 'prompt') return (props.node.config?.body as string) || ''
  return (props.node.config?.message as string) || ''
})

function updateTextBody(value: string) {
  const key = props.node.type === 'prompt' ? 'body' : 'message'
  updateConfig(key, value)
}

// Buttons helpers
function addReplyButton() {
  const buttons = [...(config.value.buttons || [])]
  const id = `btn_${Date.now()}_${buttons.length}`
  buttons.push({ id, title: '', type: 'reply' })
  updateConfig('buttons', buttons)
}

function addUrlButton() {
  const buttons = [...(config.value.buttons || [])]
  const id = `btn_${Date.now()}_${buttons.length}`
  buttons.push({ id, title: '', type: 'url', url: '' })
  updateConfig('buttons', buttons)
}

function addPhoneButton() {
  const buttons = [...(config.value.buttons || [])]
  const id = `btn_${Date.now()}_${buttons.length}`
  buttons.push({ id, title: '', type: 'phone', phone_number: '' })
  updateConfig('buttons', buttons)
}

function updateButton(idx: number, field: string, value: any) {
  const buttons = [...(config.value.buttons || [])]
  buttons[idx] = { ...buttons[idx], [field]: value }
  updateConfig('buttons', buttons)
}

function removeButton(idx: number) {
  const buttons = [...(config.value.buttons || [])]
  buttons.splice(idx, 1)
  updateConfig('buttons', buttons)
}

const hasReplyButtons = computed(() =>
  (config.value.buttons || []).some((b: any) => !b.type || b.type === 'reply'),
)
const hasCtaButtons = computed(() =>
  (config.value.buttons || []).some((b: any) => b.type === 'url' || b.type === 'phone'),
)
const replyCount = computed(() =>
  (config.value.buttons || []).filter((b: any) => !b.type || b.type === 'reply').length,
)
const ctaCount = computed(() =>
  (config.value.buttons || []).filter((b: any) => b.type === 'url' || b.type === 'phone').length,
)

// HTTP headers helpers (api_call / webhook)
function addHeader() {
  const headers = { ...(config.value.headers || {}) }
  headers[''] = ''
  updateConfig('headers', headers)
}

function removeHeader(key: string) {
  const headers = { ...(config.value.headers || {}) }
  delete headers[key]
  updateConfig('headers', headers)
}

function updateHeaderKey(oldKey: string, newKey: string) {
  if (oldKey === newKey) return
  const headers = { ...(config.value.headers || {}) }
  headers[newKey] = headers[oldKey]
  delete headers[oldKey]
  updateConfig('headers', headers)
}

function updateHeaderValue(key: string, value: string) {
  const headers = { ...(config.value.headers || {}) }
  headers[key] = value
  updateConfig('headers', headers)
}

// Response mapping helpers (api_call)
function addResponseMapping() {
  const m = { ...(config.value.response_mapping || {}) }
  m[''] = ''
  updateConfig('response_mapping', m)
}

function removeResponseMapping(key: string) {
  const m = { ...(config.value.response_mapping || {}) }
  delete m[key]
  updateConfig('response_mapping', m)
}

function updateResponseMappingKey(oldKey: string, newKey: string) {
  if (oldKey === newKey) return
  const m = { ...(config.value.response_mapping || {}) }
  m[newKey] = m[oldKey]
  delete m[oldKey]
  updateConfig('response_mapping', m)
}

function updateResponseMappingValue(key: string, value: string) {
  const m = { ...(config.value.response_mapping || {}) }
  m[key] = value
  updateConfig('response_mapping', m)
}

// field_mapping helpers (api_call → contact fields, plan 10 S7)
function addFieldMapping() {
  const m = { ...(config.value.field_mapping || {}) }
  m[''] = ''
  updateConfig('field_mapping', m)
}

function removeFieldMapping(key: string) {
  const m = { ...(config.value.field_mapping || {}) }
  delete m[key]
  updateConfig('field_mapping', m)
}

function updateFieldMappingKey(oldKey: string, newKey: string) {
  if (oldKey === newKey) return
  const m = { ...(config.value.field_mapping || {}) }
  m[newKey] = m[oldKey]
  delete m[oldKey]
  updateConfig('field_mapping', m)
}

function updateFieldMappingValue(key: string, value: string) {
  const m = { ...(config.value.field_mapping || {}) }
  m[key] = value
  updateConfig('field_mapping', m)
}

// Timing schedule
const defaultSchedule = [
  { day: 'monday', enabled: true, start_time: '09:00', end_time: '17:00' },
  { day: 'tuesday', enabled: true, start_time: '09:00', end_time: '17:00' },
  { day: 'wednesday', enabled: true, start_time: '09:00', end_time: '17:00' },
  { day: 'thursday', enabled: true, start_time: '09:00', end_time: '17:00' },
  { day: 'friday', enabled: true, start_time: '09:00', end_time: '17:00' },
  { day: 'saturday', enabled: false, start_time: '09:00', end_time: '17:00' },
  { day: 'sunday', enabled: false, start_time: '09:00', end_time: '17:00' },
]
const schedule = computed(() => config.value.schedule || defaultSchedule)

function updateScheduleEntry(idx: number, field: string, value: any) {
  const sched = [...schedule.value]
  sched[idx] = { ...sched[idx], [field]: value }
  updateConfig('schedule', sched)
}

const gotoFlowTargets = computed(() =>
  (props.availableFlows || []).filter((f) => f.id !== props.currentFlowId),
)

// --- CRM nodes (plan 10, S7) ---

/**
 * Action types, contact fields and segments come from the backend so the three
 * editors that configure actions cannot drift from the library, and a field
 * added in Settings shows up here without a code change.
 */
const availableActionTypes = ref<string[]>([])
const contactFields = ref<{ key: string; label: string }[]>([])
const segments = ref<{ id: string; name: string }[]>([])

onMounted(() => {
  automationsService.catalog()
    .then((response) => {
      availableActionTypes.value = unwrapResponse<{ actions?: string[] } | null>(response)?.actions || []
    })
    .catch(() => { availableActionTypes.value = [] })

  contactFieldsService.list()
    .then((response) => {
      const rows = unwrapResponse<{ fields?: ContactField[] } | null>(response)?.fields || []
      contactFields.value = rows.map((f) => ({ key: f.key, label: f.label || f.key }))
    })
    .catch(() => { contactFields.value = [] })

  segmentsService.list()
    .then((response) => {
      const rows = unwrapResponse<{ segments?: Segment[] } | null>(response)?.segments || []
      segments.value = rows.map((sg) => ({ id: sg.id, name: sg.name }))
    })
    .catch(() => { segments.value = [] })
})

/** The node stores a plain array; the shared editor wants ids to key on. */
const crmActions = computed<CrmActionSpec[]>(() =>
  ((config.value.actions as any[]) || []).map((a, i) => ({
    id: a.id || `a${i}`,
    type: a.type,
    config: a.config || {}
  }))
)

function setCrmActions(next: CrmActionSpec[]) {
  updateConfig('actions', next.map(a => ({ id: a.id, type: a.type, config: a.config })))
}

/**
 * The filter is edited as JSON. Invalid text is kept on screen rather than
 * discarded — losing what someone typed because it is not yet parseable is
 * worse than storing it a keystroke later.
 */
const filterDraft = ref<string | null>(null)

const filterJSON = computed(() => {
  if (filterDraft.value !== null) return filterDraft.value
  const filter = config.value.filter
  return filter ? JSON.stringify(filter, null, 2) : ''
})

function setFilterJSON(raw: string) {
  filterDraft.value = raw
  if (!raw.trim()) {
    updateConfig('filter', undefined)
    return
  }
  try {
    updateConfig('filter', JSON.parse(raw))
  } catch {
    // Left as typed; the value is committed once it parses.
  }
}

function typeLabel(type: string): string {
  const key = `flowBuilder.nodeTypes.${type}`
  return te(key) ? t(key) : type
}

// Shown as code in the hints, so they are not translated.
const placeholderExample = '{{customer_name}}'
const codeSamples = { responsePath: 'data.user.name', yes: 'true', no: 'false', open: 'in_hours', closed: 'out_of_hours' }

const buttonTypeLabel: Record<string, string> = {
  reply: 'flowBuilder.replyButton',
  url: 'flowBuilder.urlButton',
  phone: 'flowBuilder.phoneButton',
}
</script>

<template>
  <div class="space-y-4 p-4">
    <div class="flex items-center justify-between">
      <h3 class="font-semibold text-sm">{{ typeLabel(node.type) }}</h3>
      <Button v-if="node.type !== 'start'" variant="ghost" size="icon" class="h-7 w-7 text-muted-foreground hover:bg-destructive/10 hover:text-destructive" @click="emit('delete')">
        <Trash2 class="h-3.5 w-3.5" />
      </Button>
    </div>

    <!-- Start: nothing to configure beyond the label. -->
    <p v-if="node.type === 'start'" class="text-xs text-muted-foreground">
      {{ $t('flowBuilder.node.startHint') }}
    </p>

    <!-- Label -->
    <div v-if="node.type !== 'start'" class="space-y-1.5">
      <Label class="text-xs">{{ $t('flowBuilder.node.label') }}</Label>
      <Input :model-value="node.label" @update:model-value="(v) => updateLabel(String(v ?? ''))" class="h-8 text-sm" />
    </div>

    <!-- text (message OR prompt) -->
    <template v-if="isTextNode">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.message') }}</Label>
        <Textarea
          :model-value="textBodyValue"
          @update:model-value="(v: string) => updateTextBody(String(v ?? ''))"
          :placeholder="$t('flowBuilder.messagePlaceholder')"
          class="min-h-[80px] text-xs"
        />
        <I18nT keypath="flowBuilder.node.placeholdersHint" tag="p" class="text-[10px] text-muted-foreground">
          <template #example><code>{{ placeholderExample }}</code></template>
        </I18nT>
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.expectedResponse') }}</Label>
        <Select :model-value="expectedResponse" @update:model-value="(v: any) => setExpectedResponse(v)">
          <SelectTrigger class="h-8 text-sm" :aria-label="$t('flowBuilder.node.expectedResponse')"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="none">{{ $t('flowBuilder.node.responseNone') }}</SelectItem>
            <SelectItem value="text">{{ $t('flowBuilder.textInput') }}</SelectItem>
            <SelectItem value="number">{{ $t('flowBuilder.numberInput') }}</SelectItem>
            <SelectItem value="email">{{ $t('flowBuilder.emailInput') }}</SelectItem>
            <SelectItem value="phone">{{ $t('common.phone') }}</SelectItem>
            <SelectItem value="date">{{ $t('flowBuilder.dateInput') }}</SelectItem>
            <SelectItem value="select">{{ $t('flowBuilder.node.responseSelect') }}</SelectItem>
          </SelectContent>
        </Select>
        <p class="text-[10px] text-muted-foreground">{{ $t('flowBuilder.node.waitsForReply') }}</p>
      </div>
      <template v-if="node.type === 'prompt'">
        <div class="space-y-1.5">
          <Label class="text-xs">{{ $t('flowBuilder.node.storeResponseAs') }}</Label>
          <Input
            :model-value="config.store_as || ''"
            @update:model-value="(v: string) => updateConfig('store_as', v)"
            placeholder="variable_name"
            class="h-8 text-sm font-mono"
          />
          <p class="text-[10px] text-muted-foreground">
            {{ $t('flowBuilder.node.sessionVariableHint') }}
          </p>
        </div>
        <div class="space-y-1.5">
          <Label class="text-xs">{{ $t('flowBuilder.node.saveToContactField') }}</Label>
          <Select
            :model-value="config.save_to_field || '__none__'"
            @update:model-value="(v: any) => updateConfig('save_to_field', v === '__none__' ? '' : v)"
          >
            <SelectTrigger class="h-8 text-sm" :aria-label="$t('flowBuilder.node.saveToContactField')"><SelectValue :placeholder="$t('flowBuilder.node.dontSave')" /></SelectTrigger>
            <SelectContent>
              <SelectItem value="__none__">{{ $t('flowBuilder.node.dontSave') }}</SelectItem>
              <SelectItem v-for="f in contactFields" :key="f.key" :value="f.key">
                {{ f.label }}
              </SelectItem>
            </SelectContent>
          </Select>
          <p class="text-[10px] text-muted-foreground">
            {{ $t('flowBuilder.node.saveToFieldHint') }}
          </p>
        </div>
        <div class="space-y-1.5">
          <Label class="text-xs">{{ $t('flowBuilder.node.validationRegexOptional') }}</Label>
          <Input
            :model-value="config.validation_regex || ''"
            @update:model-value="(v: string) => updateConfig('validation_regex', v)"
            placeholder="^[0-9]+$"
            class="h-8 text-xs font-mono"
          />
        </div>
        <div class="space-y-1.5">
          <Label class="text-xs">{{ $t('flowBuilder.node.validationErrorMessage') }}</Label>
          <Input
            :model-value="config.validation_error || ''"
            @update:model-value="(v: string) => updateConfig('validation_error', v)"
            :placeholder="$t('flowBuilder.defaultValidationError')"
            class="h-8 text-xs"
          />
        </div>
        <div class="space-y-1.5">
          <Label class="text-xs">{{ $t('flowBuilder.node.maxRetries') }}</Label>
          <Input
            type="number"
            :model-value="String(config.max_retries ?? 3)"
            @update:model-value="(v: string) => updateConfig('max_retries', parseInt(v) || 3)"
            class="h-8 text-sm"
            min="1"
            max="10"
          />
        </div>
      </template>
    </template>

    <!-- buttons -->
    <template v-if="node.type === 'buttons'">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.body') }}</Label>
        <Textarea
          :model-value="config.body || ''"
          @update:model-value="(v: string) => updateConfig('body', v)"
          :placeholder="$t('flowBuilder.node.buttonsBodyPlaceholder')"
          class="min-h-[60px] text-xs"
        />
      </div>
      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
          <Label class="text-xs">{{ $t('flowBuilder.node.buttonOptionsCount', { count: (config.buttons || []).length, max: hasCtaButtons ? 2 : 10 }) }}</Label>
        </div>
        <div class="flex gap-1">
          <Button variant="outline" size="sm" class="h-7 text-xs" :disabled="hasCtaButtons || replyCount >= 10" @click="addReplyButton">
            <Plus class="h-3 w-3 mr-0.5" /> {{ $t('flowBuilder.replyButton') }}
          </Button>
          <Button variant="outline" size="sm" class="h-7 text-xs" :disabled="hasReplyButtons || ctaCount >= 2" @click="addUrlButton">
            <Plus class="h-3 w-3 mr-0.5" /> {{ $t('flowBuilder.urlButton') }}
          </Button>
          <Button variant="outline" size="sm" class="h-7 text-xs" :disabled="hasReplyButtons || ctaCount >= 2" @click="addPhoneButton">
            <Plus class="h-3 w-3 mr-0.5" /> {{ $t('flowBuilder.phoneButton') }}
          </Button>
        </div>
        <div v-for="(btn, idx) in (config.buttons || [])" :key="btn.id || idx" class="p-2 border rounded-md space-y-2 bg-muted/30">
          <div class="flex items-center gap-1">
            <span class="text-[10px] uppercase text-muted-foreground w-12">{{ $t(buttonTypeLabel[btn.type || 'reply'] || buttonTypeLabel.reply) }}</span>
            <Input
              :model-value="btn.title || ''"
              @update:model-value="(v: string) => updateButton(Number(idx), 'title', v)"
              :placeholder="$t('flowBuilder.buttonTitle')"
              class="h-7 text-xs flex-1"
            />
            <Button variant="ghost" size="icon" class="h-6 w-6 text-muted-foreground hover:bg-destructive/10 hover:text-destructive" :aria-label="$t('flowBuilder.node.removeButton')" @click="removeButton(Number(idx))">
              <Trash2 class="h-3 w-3" />
            </Button>
          </div>
          <Input
            :model-value="btn.id || ''"
            @update:model-value="(v: string) => updateButton(Number(idx), 'id', v)"
            placeholder="button_id"
            class="h-7 text-xs font-mono"
          />
          <Input
            v-if="btn.type === 'url'"
            :model-value="btn.url || ''"
            @update:model-value="(v: string) => updateButton(Number(idx), 'url', v)"
            placeholder="https://example.com"
            class="h-7 text-xs font-mono"
          />
          <Input
            v-if="btn.type === 'phone'"
            :model-value="btn.phone_number || ''"
            @update:model-value="(v: string) => updateButton(Number(idx), 'phone_number', v)"
            placeholder="+1234567890"
            class="h-7 text-xs font-mono"
          />
        </div>
        <p class="text-[10px] text-muted-foreground">{{ $t('flowBuilder.node.buttonsHint') }}</p>
      </div>

      <!-- Input — buttons always expect a button selection; surface this
           for visual consistency with text nodes. -->
      <div class="pt-2 border-t space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.expectedResponse') }}</Label>
        <Select model-value="button" disabled>
          <SelectTrigger class="h-8 text-sm" :aria-label="$t('flowBuilder.node.expectedResponse')"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="button">{{ $t('flowBuilder.selectionInput') }}</SelectItem>
          </SelectContent>
        </Select>
      </div>

      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.storeResponseAsOptional') }}</Label>
        <Input
          :model-value="config.store_as || ''"
          @update:model-value="(v: string) => updateConfig('store_as', v)"
          placeholder="variable_name"
          class="h-8 text-sm font-mono"
        />
        <p class="text-[10px] text-muted-foreground">{{ $t('flowBuilder.node.storeButtonHint') }}</p>
      </div>

    </template>

    <!-- api_call -->
    <template v-if="node.type === 'api_call'">
      <div class="space-y-1.5">
        <Label class="text-xs">URL</Label>
        <Input
          :model-value="config.url || ''"
          @update:model-value="(v: string) => updateConfig('url', v)"
          placeholder="https://api.example.com/endpoint"
          class="h-8 text-xs font-mono"
        />
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.method') }}</Label>
        <Select :model-value="config.method || 'GET'" @update:model-value="(v: any) => updateConfig('method', v)">
          <SelectTrigger class="h-8 text-sm" :aria-label="$t('flowBuilder.method')"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="GET">GET</SelectItem>
            <SelectItem value="POST">POST</SelectItem>
            <SelectItem value="PUT">PUT</SelectItem>
            <SelectItem value="PATCH">PATCH</SelectItem>
          </SelectContent>
        </Select>
      </div>
      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
          <Label class="text-xs">{{ $t('flowBuilder.headers') }}</Label>
          <Button variant="outline" size="sm" class="h-6 text-xs" @click="addHeader">
            <Plus class="h-3 w-3 mr-1" /> {{ $t('common.add') }}
          </Button>
        </div>
        <div v-for="(val, key) in (config.headers || {})" :key="String(key)" class="flex items-center gap-1">
          <Input :model-value="String(key)" @update:model-value="(v: string) => updateHeaderKey(String(key), v)" :placeholder="$t('flowBuilder.keyPlaceholder')" class="h-7 text-xs flex-1" />
          <Input :model-value="String(val)" @update:model-value="(v: string) => updateHeaderValue(String(key), v)" :placeholder="$t('flowBuilder.valuePlaceholder')" class="h-7 text-xs flex-1" />
          <Button variant="ghost" size="icon" class="h-6 w-6 text-muted-foreground hover:bg-destructive/10 hover:text-destructive" @click="removeHeader(String(key))">
            <Trash2 class="h-3 w-3" />
          </Button>
        </div>
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.body') }}</Label>
        <Textarea
          :model-value="config.body || ''"
          @update:model-value="(v: string) => updateConfig('body', v)"
          placeholder='{"phone": "{{phone_number}}"}'
          class="min-h-[60px] text-xs font-mono"
        />
      </div>
      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
          <Label class="text-xs">{{ $t('flowBuilder.responseMapping') }}</Label>
          <Button variant="outline" size="sm" class="h-6 text-xs" @click="addResponseMapping">
            <Plus class="h-3 w-3 mr-1" /> {{ $t('common.add') }}
          </Button>
        </div>
        <I18nT keypath="flowBuilder.node.responseMappingHint" tag="p" class="text-[10px] text-muted-foreground">
          <template #example><code>{{ codeSamples.responsePath }}</code></template>
        </I18nT>
        <div v-for="(val, key) in (config.response_mapping || {})" :key="String(key)" class="flex items-center gap-1">
          <Input :model-value="String(key)" @update:model-value="(v: string) => updateResponseMappingKey(String(key), v)" placeholder="var_name" class="h-7 text-xs flex-1 font-mono" />
          <Input :model-value="String(val)" @update:model-value="(v: string) => updateResponseMappingValue(String(key), v)" placeholder="path.to.field" class="h-7 text-xs flex-1 font-mono" />
          <Button variant="ghost" size="icon" class="h-6 w-6 text-muted-foreground hover:bg-destructive/10 hover:text-destructive" @click="removeResponseMapping(String(key))">
            <Trash2 class="h-3 w-3" />
          </Button>
        </div>
      </div>
      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
          <Label class="text-xs">{{ $t('flowBuilder.node.saveToContactFields') }}</Label>
          <Button variant="outline" size="sm" class="h-6 text-xs" @click="addFieldMapping">
            <Plus class="h-3 w-3 mr-1" /> {{ $t('common.add') }}
          </Button>
        </div>
        <p class="text-[10px] text-muted-foreground">
          {{ $t('flowBuilder.node.fieldMappingHint') }}
        </p>
        <div v-for="(val, key) in (config.field_mapping || {})" :key="String(key)" class="flex items-center gap-1">
          <Select
            :model-value="String(key)"
            @update:model-value="(v: any) => updateFieldMappingKey(String(key), String(v))"
          >
            <SelectTrigger class="h-7 flex-1 text-xs" :aria-label="$t('flowBuilder.node.field')"><SelectValue :placeholder="$t('flowBuilder.node.field')" /></SelectTrigger>
            <SelectContent>
              <SelectItem v-for="f in contactFields" :key="f.key" :value="f.key">{{ f.label }}</SelectItem>
            </SelectContent>
          </Select>
          <Input
            :model-value="String(val)"
            @update:model-value="(v: string) => updateFieldMappingValue(String(key), v)"
            placeholder="path.to.field"
            class="h-7 flex-1 text-xs font-mono"
          />
          <Button variant="ghost" size="icon" class="h-6 w-6 text-muted-foreground hover:bg-destructive/10 hover:text-destructive" @click="removeFieldMapping(String(key))">
            <Trash2 class="h-3 w-3" />
          </Button>
        </div>
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.messageTemplateOptional') }}</Label>
        <Textarea
          :model-value="config.message_template || ''"
          @update:model-value="(v: string) => updateConfig('message_template', v)"
          :placeholder="$t('flowBuilder.node.messageTemplatePlaceholder')"
          class="min-h-[50px] text-xs"
        />
        <p class="text-[10px] text-muted-foreground">{{ $t('flowBuilder.node.messageTemplateHint') }}</p>
      </div>
    </template>

    <!-- condition -->
    <template v-if="node.type === 'condition'">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.expression') }}</Label>
        <Textarea
          :model-value="config.expression || ''"
          @update:model-value="(v: string) => updateConfig('expression', v)"
          placeholder='tier == "premium" and amount > 100'
          class="min-h-[60px] text-xs font-mono"
        />
        <I18nT keypath="flowBuilder.node.conditionHint" tag="p" class="text-[10px] text-muted-foreground">
          <template #yes><code>{{ codeSamples.yes }}</code></template>
          <template #no><code>{{ codeSamples.no }}</code></template>
        </I18nT>
      </div>
    </template>

    <!-- timing -->
    <template v-if="node.type === 'timing'">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.schedule') }}</Label>
        <div v-for="(entry, idx) in schedule" :key="idx" class="flex items-center gap-1.5 text-xs">
          <span class="w-12">{{ te(`flowBuilder.node.daysShort.${entry.day}`) ? t(`flowBuilder.node.daysShort.${entry.day}`) : entry.day.slice(0, 3) }}</span>
          <Switch :checked="entry.enabled" @update:checked="(v: boolean) => updateScheduleEntry(Number(idx), 'enabled', v)" />
          <Input
            v-if="entry.enabled"
            type="time"
            :model-value="entry.start_time"
            @update:model-value="(v: string) => updateScheduleEntry(Number(idx), 'start_time', v)"
            class="h-8 text-xs w-28"
          />
          <span v-if="entry.enabled" class="text-muted-foreground">-</span>
          <Input
            v-if="entry.enabled"
            type="time"
            :model-value="entry.end_time"
            @update:model-value="(v: string) => updateScheduleEntry(Number(idx), 'end_time', v)"
            class="h-8 text-xs w-28"
          />
        </div>
        <I18nT keypath="flowBuilder.node.timingHint" tag="p" class="text-[10px] text-muted-foreground">
          <template #open><code>{{ codeSamples.open }}</code></template>
          <template #closed><code>{{ codeSamples.closed }}</code></template>
        </I18nT>
      </div>
    </template>

    <!-- transfer -->
    <template v-if="node.type === 'transfer'">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.transferBody') }}</Label>
        <Textarea
          :model-value="config.body || ''"
          @update:model-value="(v: string) => updateConfig('body', v)"
          :placeholder="$t('flowBuilder.node.transferBodyPlaceholder')"
          class="min-h-[50px] text-xs"
        />
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('agentTransfers.team') }}</Label>
        <Select :model-value="config.team_id || '_general'" @update:model-value="(v: any) => updateConfig('team_id', v)">
          <SelectTrigger class="h-8 text-sm" :aria-label="$t('agentTransfers.team')"><SelectValue :placeholder="$t('agentTransfers.generalQueue')" /></SelectTrigger>
          <SelectContent>
            <SelectItem value="_general">{{ $t('agentTransfers.generalQueue') }}</SelectItem>
            <SelectItem v-for="team in teamsStore.teams" :key="team.id" :value="team.id">
              {{ team.name }}
            </SelectItem>
          </SelectContent>
        </Select>
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.notesForAgents') }}</Label>
        <Textarea
          :model-value="config.notes || ''"
          @update:model-value="(v: string) => updateConfig('notes', v)"
          :placeholder="$t('flowBuilder.node.notesPlaceholder')"
          class="min-h-[50px] text-xs"
        />
      </div>
    </template>

    <!-- end -->
    <template v-if="node.type === 'end'">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.finalMessageOptional') }}</Label>
        <Textarea
          :model-value="config.message || ''"
          @update:model-value="(v: string) => updateConfig('message', v)"
          :placeholder="$t('flowBuilder.node.finalMessagePlaceholder')"
          class="min-h-[60px] text-xs"
        />
      </div>
    </template>

    <!-- goto_flow -->
    <template v-if="node.type === 'goto_flow'">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.targetFlow') }}</Label>
        <Select :model-value="config.flow_id || 'none'" @update:model-value="(v: any) => updateConfig('flow_id', v === 'none' ? '' : v)">
          <SelectTrigger class="h-8 text-sm" :aria-label="$t('flowBuilder.node.targetFlow')"><SelectValue :placeholder="$t('flowBuilder.selectFlow')" /></SelectTrigger>
          <SelectContent>
            <SelectItem value="none">{{ $t('flowBuilder.node.selectFlowEllipsis') }}</SelectItem>
            <SelectItem v-for="flow in gotoFlowTargets" :key="flow.id" :value="flow.id">
              {{ flow.name }}
            </SelectItem>
          </SelectContent>
        </Select>
        <p class="text-[10px] text-muted-foreground">{{ $t('flowBuilder.node.gotoHint') }}</p>
      </div>
    </template>

    <!-- whatsapp_flow -->
    <template v-if="node.type === 'whatsapp_flow'">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.whatsappFlowId') }}</Label>
        <Input
          :model-value="config.flow_id || ''"
          @update:model-value="(v: string) => updateConfig('flow_id', v)"
          :placeholder="$t('flowBuilder.node.metaFlowIdPlaceholder')"
          class="h-8 text-xs font-mono"
        />
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.header') }}</Label>
        <Input
          :model-value="config.header || ''"
          @update:model-value="(v: string) => updateConfig('header', v)"
          class="h-8 text-xs"
        />
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.body') }}</Label>
        <Textarea
          :model-value="config.body || ''"
          @update:model-value="(v: string) => updateConfig('body', v)"
          class="min-h-[50px] text-xs"
        />
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.ctaLabel') }}</Label>
        <Input
          :model-value="config.cta || ''"
          @update:model-value="(v: string) => updateConfig('cta', v)"
          :placeholder="$t('flowBuilder.buttonTextPlaceholder')"
          class="h-8 text-xs"
        />
      </div>
    </template>

    <!-- webhook -->
    <!-- CRM action (plan 10, S7): the same editor the automation builder and
         keyword rules use. -->
    <template v-if="node.type === 'crm_action'">
      <CrmActionList
        :model-value="crmActions"
        :available-types="availableActionTypes"
        @update:model-value="setCrmActions"
      />
      <label class="flex items-center gap-2 text-[11px] text-muted-foreground">
        <Switch
          :model-value="!!config.show_error_handle"
          @update:model-value="(v: boolean) => updateConfig('show_error_handle', v)"
        />
        {{ $t('flowBuilder.node.addErrorBranch') }}
      </label>
      <p class="text-[10px] text-muted-foreground">
        {{ $t('flowBuilder.node.errorBranchHint') }}
      </p>
    </template>

    <!-- CRM condition: branches on the contact, not on what they typed. -->
    <template v-if="node.type === 'crm_condition'">
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('segments.segment') }}</Label>
        <Select
          :model-value="config.segment_id || '__filter__'"
          @update:model-value="(v: any) => updateConfig('segment_id', v === '__filter__' ? '' : v)"
        >
          <SelectTrigger class="h-8 text-sm" :aria-label="$t('segments.segment')"><SelectValue :placeholder="$t('flowBuilder.node.useFilter')" /></SelectTrigger>
          <SelectContent>
            <SelectItem value="__filter__">{{ $t('flowBuilder.node.useFilter') }}</SelectItem>
            <SelectItem v-for="seg in segments" :key="seg.id" :value="seg.id">
              {{ seg.name }}
            </SelectItem>
          </SelectContent>
        </Select>
        <p class="text-[10px] text-muted-foreground">
          {{ $t('flowBuilder.node.segmentHint') }}
        </p>
      </div>
      <div v-if="!config.segment_id" class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.filterJson') }}</Label>
        <Textarea
          :model-value="filterJSON"
          @update:model-value="(v: string) => setFilterJSON(v)"
          :rows="4"
          placeholder='{"op":"and","rules":[{"field":"tags","operator":"contains_any","value":["VIP"]}]}'
          class="text-xs font-mono"
        />
      </div>
    </template>

    <template v-if="node.type === 'webhook'">
      <div class="space-y-1.5">
        <Label class="text-xs">URL</Label>
        <Input
          :model-value="config.url || ''"
          @update:model-value="(v: string) => updateConfig('url', v)"
          placeholder="https://example.com/hook"
          class="h-8 text-xs font-mono"
        />
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.method') }}</Label>
        <Select :model-value="config.method || 'POST'" @update:model-value="(v: any) => updateConfig('method', v)">
          <SelectTrigger class="h-8 text-sm" :aria-label="$t('flowBuilder.method')"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="GET">GET</SelectItem>
            <SelectItem value="POST">POST</SelectItem>
            <SelectItem value="PUT">PUT</SelectItem>
            <SelectItem value="PATCH">PATCH</SelectItem>
          </SelectContent>
        </Select>
      </div>
      <div class="space-y-1.5">
        <div class="flex items-center justify-between">
          <Label class="text-xs">{{ $t('flowBuilder.headers') }}</Label>
          <Button variant="outline" size="sm" class="h-6 text-xs" @click="addHeader">
            <Plus class="h-3 w-3 mr-1" /> {{ $t('common.add') }}
          </Button>
        </div>
        <div v-for="(val, key) in (config.headers || {})" :key="String(key)" class="flex items-center gap-1">
          <Input :model-value="String(key)" @update:model-value="(v: string) => updateHeaderKey(String(key), v)" :placeholder="$t('flowBuilder.keyPlaceholder')" class="h-7 text-xs flex-1" />
          <Input :model-value="String(val)" @update:model-value="(v: string) => updateHeaderValue(String(key), v)" :placeholder="$t('flowBuilder.valuePlaceholder')" class="h-7 text-xs flex-1" />
          <Button variant="ghost" size="icon" class="h-6 w-6 text-muted-foreground hover:bg-destructive/10 hover:text-destructive" @click="removeHeader(String(key))">
            <Trash2 class="h-3 w-3" />
          </Button>
        </div>
      </div>
      <div class="space-y-1.5">
        <Label class="text-xs">{{ $t('flowBuilder.node.body') }}</Label>
        <Textarea
          :model-value="config.body || ''"
          @update:model-value="(v: string) => updateConfig('body', v)"
          class="min-h-[50px] text-xs font-mono"
        />
      </div>
    </template>

    <!-- Skip condition. Evaluated by the runner before executing the
         node; truthy → fall through via the default edge without
         sending anything.

         Hidden for nodes whose whole purpose is branching (condition /
         buttons / timing — they have no default edge) and terminal
         nodes (end / transfer / goto_flow) where there's nothing to
         skip past. -->
    <div
      v-if="!['start', 'end', 'transfer', 'goto_flow', 'condition', 'buttons', 'timing'].includes(node.type)"
      class="pt-2 border-t space-y-1.5"
    >
      <Label class="text-xs">{{ $t('flowBuilder.node.skipConditionOptional') }}</Label>
      <Input
        :model-value="config.skip_condition || ''"
        @update:model-value="(v: string) => updateConfig('skip_condition', v)"
        placeholder='tier == "premium"'
        class="h-8 text-xs font-mono"
      />
      <p class="text-[10px] text-muted-foreground">{{ $t('flowBuilder.node.skipConditionHint') }}</p>
    </div>
  </div>
</template>
