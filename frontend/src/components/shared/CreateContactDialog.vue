<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { contactsService, accountsService, contactFieldsService, type ContactField } from '@/services/api'
import TagPicker from './TagPicker.vue'
import { toast } from 'vue-sonner'
import { Loader2 } from 'lucide-vue-next'
import { getErrorMessage, unwrapResponse } from '@/lib/api-utils'
import type { Contact } from '@/stores/contacts'

const { t } = useI18n()

interface Props {
  open: boolean
}

const props = defineProps<Props>()
const emit = defineEmits<{
  'update:open': [value: boolean]
  'created': [contact: any]
}>()

interface ContactFormData {
  phone_number: string
  profile_name: string
  whatsapp_account: string
  tags: string[]
}

const defaultFormData: ContactFormData = { phone_number: '', profile_name: '', whatsapp_account: '', tags: [] }

const formData = ref<ContactFormData>({ ...defaultFormData })
const isSubmitting = ref(false)
const availableAccounts = ref<{ id: string; name: string; phone_number: string }[]>([])

/**
 * The organization's required fields, asked for up front.
 *
 * The server refuses a contact typed in by hand without them, and this dialog
 * used to offer no way to give them — so the moment an admin marked any field
 * required, nobody could add a contact from the UI at all. Fields with a
 * default are shown filled in, so the person can see what the contact will get.
 */
const contactFields = ref<ContactField[]>([])
const fieldValues = ref<Record<string, any>>({})
const requiredFields = computed(() =>
  contactFields.value.filter(field => field.is_required && !field.archived_at)
)

watch(() => props.open, (isOpen) => {
  if (isOpen) {
    formData.value = { ...defaultFormData, tags: [] }
    fieldValues.value = {}
    fetchAccounts()
    fetchFields()
  }
})

async function fetchFields() {
  try {
    const data = unwrapResponse<{ fields?: ContactField[] }>(await contactFieldsService.list())
    contactFields.value = data.fields || []
    const prefilled: Record<string, any> = {}
    for (const field of requiredFields.value) {
      const fallback = field.default_value?.value
      if (fallback !== undefined && fallback !== null) prefilled[field.key] = String(fallback)
    }
    fieldValues.value = prefilled
  } catch {
    // The server still enforces required fields; without the list the dialog
    // just cannot help fill them in.
    contactFields.value = []
  }
}

/** Only the values somebody gave; an empty box is "not set", not "". */
function filledFieldValues(): Record<string, any> | undefined {
  const out: Record<string, any> = {}
  for (const [key, value] of Object.entries(fieldValues.value)) {
    if (value !== undefined && value !== null && String(value).trim() !== '') out[key] = value
  }
  return Object.keys(out).length ? out : undefined
}

async function fetchAccounts() {
  try {
    const response = await accountsService.list()
    const responseData = unwrapResponse<{ accounts?: { id: string; name: string; phone_number: string }[] }>(response)
    availableAccounts.value = responseData.accounts || []
  } catch (error) {
    // Silently fail - accounts are optional
  }
}

async function saveContact() {
  if (!formData.value.phone_number.trim()) {
    toast.error(t('contacts.phoneRequired'))
    return
  }
  const fields = filledFieldValues()
  const missing = requiredFields.value.filter(field => fields?.[field.key] === undefined)
  if (missing.length) {
    toast.error(t('contacts.requiredFieldsMissing', { fields: missing.map(field => field.label).join(', ') }))
    return
  }
  isSubmitting.value = true
  try {
    const response = await contactsService.create({
      phone_number: formData.value.phone_number.trim(),
      profile_name: formData.value.profile_name.trim() || undefined,
      whatsapp_account: formData.value.whatsapp_account || undefined,
      tags: formData.value.tags.length > 0 ? formData.value.tags : undefined,
      fields
    })
    const contact = unwrapResponse<Contact>(response)
    toast.success(t('common.createdSuccess', { resource: t('resources.Contact') }))
    emit('update:open', false)
    emit('created', contact)
  } catch (error) {
    toast.error(getErrorMessage(error, t('common.failedCreate', { resource: t('resources.contact') })))
  } finally {
    isSubmitting.value = false
  }
}

function closeDialog() {
  emit('update:open', false)
}
</script>

<template>
  <Dialog :open="open" @update:open="emit('update:open', $event)">
    <DialogContent class="sm:max-w-md">
      <DialogHeader>
        <DialogTitle>{{ $t('contacts.createTitle') }}</DialogTitle>
        <DialogDescription>{{ $t('contacts.createDesc') }}</DialogDescription>
      </DialogHeader>
      <div class="space-y-4 py-4">
        <div class="space-y-2">
          <Label>{{ $t('contacts.phoneNumber') }} <span class="text-destructive">*</span></Label>
          <Input v-model="formData.phone_number" :placeholder="$t('contacts.phonePlaceholder')" />
          <p class="text-xs text-muted-foreground">{{ $t('contacts.phoneHint') }}</p>
        </div>
        <div class="space-y-2">
          <Label>{{ $t('contacts.profileName') }}</Label>
          <Input v-model="formData.profile_name" :placeholder="$t('contacts.namePlaceholder')" />
        </div>
        <div v-for="field in requiredFields" :key="field.id" class="space-y-2">
          <Label :for="`new-contact-field-${field.key}`">
            {{ field.label }} <span class="text-destructive">*</span>
          </Label>
          <Select v-if="field.type === 'dropdown'" v-model="fieldValues[field.key]">
            <SelectTrigger :id="`new-contact-field-${field.key}`" :aria-label="field.label">
              <SelectValue :placeholder="t('contactFields.notSet')" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem v-for="option in field.options || []" :key="option.value" :value="option.value">
                {{ option.label }}
              </SelectItem>
            </SelectContent>
          </Select>
          <Input
            v-else
            :id="`new-contact-field-${field.key}`"
            v-model="fieldValues[field.key]"
            :type="field.type === 'number' ? 'number' : field.type === 'date' ? 'date' : field.type === 'email' ? 'email' : 'text'"
          />
        </div>
        <div v-if="availableAccounts.length > 0" class="space-y-2">
          <Label>{{ $t('contacts.whatsappAccount') }}</Label>
          <Select v-model="formData.whatsapp_account">
            <SelectTrigger :aria-label="$t('contacts.selectAccount')">
              <SelectValue :placeholder="$t('contacts.selectAccount')" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem v-for="account in availableAccounts" :key="account.id" :value="account.name">
                {{ account.name }} ({{ account.phone_number }})
              </SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div class="space-y-2">
          <Label>{{ $t('contacts.tags') }}</Label>
          <TagPicker v-model="formData.tags" stay-open-on-outside-click />
        </div>
      </div>
      <div class="flex justify-end gap-2">
        <Button variant="outline" @click="closeDialog">{{ $t('common.cancel') }}</Button>
        <Button @click="saveContact" :disabled="isSubmitting">
          <Loader2 v-if="isSubmitting" class="h-4 w-4 mr-2 animate-spin" />
          {{ $t('common.create') }}
        </Button>
      </div>
    </DialogContent>
  </Dialog>
</template>
