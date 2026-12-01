<script setup lang="ts">
/**
 * Search for one contact by name or number (review FED-04, FE-03).
 *
 * The same picker was written three times, each with the same race: typing
 * quickly could leave the slower results for an earlier query on screen.
 * Searches here go through useLatestRequest, so only the newest one is shown.
 */
import { ref, watch, onBeforeUnmount } from 'vue'
import { useI18n } from 'vue-i18n'
import { Input } from '@/components/ui/input'
import { Loader2 } from 'lucide-vue-next'
import { contactsService } from '@/services/api'
import { useLatestRequest } from '@/composables/useListViewState'
import { unwrapResponse } from '@/lib/api-utils'

export interface ContactPickerOption {
  id: string
  profile_name?: string
  phone_number?: string
  [key: string]: unknown
}

const props = withDefaults(defineProps<{
  /** Selected contact id; null or '' when none. */
  modelValue?: string | null
  placeholder?: string
  disabled?: boolean
  /** Text to show for a contact that is already selected when the picker opens. */
  selectedLabel?: string
  /** Characters needed before searching. */
  minChars?: number
  /** Results to show. */
  limit?: number
  debounceMs?: number
}>(), {
  modelValue: null,
  placeholder: undefined,
  disabled: false,
  selectedLabel: '',
  minChars: 2,
  limit: 10,
  debounceMs: 300
})

const emit = defineEmits<{
  'update:modelValue': [id: string | null]
  select: [contact: ContactPickerOption | null]
}>()

const { t } = useI18n()
const { run, cancel } = useLatestRequest()

const query = ref(props.modelValue ? props.selectedLabel : '')
const results = ref<ContactPickerOption[]>([])
const isSearching = ref(false)
const searched = ref(false)
/** The text shown for the current selection, so editing it can clear it. */
let chosenLabel = query.value
/** Tracked locally so a choice counts before the parent's prop catches up. */
let currentId: string | null = props.modelValue || null

function labelFor(contact: ContactPickerOption): string {
  return contact.profile_name || contact.phone_number || contact.id
}

let timer: ReturnType<typeof setTimeout> | undefined

async function search(term: string) {
  isSearching.value = true
  try {
    const found = await run(async () => {
      const data = unwrapResponse<{ contacts?: ContactPickerOption[] } | ContactPickerOption[] | null>(
        await contactsService.list({ search: term, limit: props.limit }),
      )
      return Array.isArray(data) ? data : data?.contacts || []
    })
    // null means a newer search has started; leave the screen to that one.
    if (found === null) return
    results.value = found
    searched.value = true
    isSearching.value = false
  } catch {
    results.value = []
    searched.value = true
    isSearching.value = false
  }
}

watch(query, (term) => {
  clearTimeout(timer)
  // Editing the text of a chosen contact means a different contact is wanted.
  if (currentId && term !== chosenLabel) {
    chosenLabel = ''
    currentId = null
    emit('update:modelValue', null)
    emit('select', null)
  }
  if (currentId && term === chosenLabel) {
    results.value = []
    return
  }
  if (term.trim().length < props.minChars) {
    cancel()
    results.value = []
    searched.value = false
    isSearching.value = false
    return
  }
  timer = setTimeout(() => void search(term.trim()), props.debounceMs)
})

// A parent that resets its form clears the selection; clear the text with it.
watch(() => props.modelValue, (id) => {
  currentId = id || null
  if (!id && query.value && query.value === chosenLabel) {
    chosenLabel = ''
    query.value = ''
  } else if (id && !query.value && props.selectedLabel) {
    chosenLabel = props.selectedLabel
    query.value = props.selectedLabel
  }
})

function choose(contact: ContactPickerOption) {
  clearTimeout(timer)
  cancel()
  chosenLabel = labelFor(contact)
  currentId = contact.id
  emit('update:modelValue', contact.id)
  emit('select', contact)
  query.value = chosenLabel
  results.value = []
  searched.value = false
  isSearching.value = false
}

onBeforeUnmount(() => clearTimeout(timer))
</script>

<template>
  <div class="space-y-1.5">
    <div class="relative">
      <Input
        v-model="query"
        :placeholder="placeholder ?? t('contactPicker.placeholder')"
        :disabled="disabled"
        autocomplete="off"
        role="combobox"
        :aria-expanded="results.length > 0"
      />
      <Loader2
        v-if="isSearching"
        class="absolute right-2.5 top-1/2 h-4 w-4 -translate-y-1/2 animate-spin text-muted-foreground"
      />
    </div>
    <ul v-if="results.length" role="listbox" class="max-h-40 overflow-y-auto rounded-md border">
      <li v-for="contact in results" :key="contact.id" role="option" :aria-selected="modelValue === contact.id">
        <button
          type="button"
          class="w-full px-3 py-1.5 text-left text-sm hover:bg-accent focus-visible:bg-accent focus-visible:outline-none"
          :class="modelValue === contact.id ? 'bg-accent' : ''"
          @click="choose(contact)"
        >
          {{ labelFor(contact) }}
          <span
            v-if="contact.profile_name && contact.phone_number"
            class="ml-1 text-xs text-muted-foreground"
          >{{ contact.phone_number }}</span>
        </button>
      </li>
    </ul>
    <p v-else-if="searched && !isSearching" class="px-1 text-xs text-muted-foreground">
      {{ t('contactPicker.noMatches') }}
    </p>
  </div>
</template>
