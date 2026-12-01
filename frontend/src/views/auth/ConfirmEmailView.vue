<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { authService } from '@/services/api'
import { getErrorMessage } from '@/lib/api-utils'
import { Button } from '@/components/ui/button'
import { MessageSquare, Loader2 } from 'lucide-vue-next'

// The link an administrator's email change sent to the new address (review
// SEC-10). Opening it is the confirmation, so it runs on arrival; it works
// once.
const { t } = useI18n()
const route = useRoute()

const token = computed(() => (route.query.token as string) || '')
const working = ref(true)
const newEmail = ref('')
const failure = ref('')

onMounted(async () => {
  if (!token.value) {
    failure.value = t('accountLinks.linkMissing')
    working.value = false
    return
  }
  try {
    const response = await authService.confirmEmail({ token: token.value })
    newEmail.value = response.data?.data?.email || ''
  } catch (e) {
    failure.value = getErrorMessage(e, t('accountLinks.linkUnusable'))
  } finally {
    working.value = false
  }
})
</script>

<template>
  <div class="min-h-screen flex items-center justify-center bg-background p-4">
    <div class="w-full max-w-md rounded-lg border border-white/[0.08] bg-white/[0.02] backdrop-blur light:bg-white light:border-gray-200 light:shadow-xl">
      <div class="p-8 space-y-1 text-center">
        <div class="flex justify-center mb-4">
          <div class="h-12 w-12 rounded-lg bg-primary flex items-center justify-center">
            <MessageSquare class="h-7 w-7 text-white" />
          </div>
        </div>
        <h2 class="text-2xl font-bold text-white light:text-gray-900">{{ $t('accountLinks.confirmEmailTitle') }}</h2>
      </div>

      <div class="px-8 pb-4 flex justify-center" role="status">
        <p v-if="working" class="flex items-center gap-2 text-sm text-white/50 light:text-gray-500">
          <Loader2 class="h-4 w-4 animate-spin" />
          {{ $t('accountLinks.confirmEmailWorking') }}
        </p>
        <p v-else-if="failure" class="text-sm text-center text-white/70 light:text-gray-600">{{ failure }}</p>
        <p v-else class="text-sm text-center text-white/70 light:text-gray-600">
          {{ $t('accountLinks.confirmEmailDone', { email: newEmail }) }}
        </p>
      </div>
      <div v-if="!working" class="px-8 pb-8">
        <RouterLink to="/login" class="block">
          <Button :variant="failure ? 'outline' : 'default'" class="w-full">{{ $t('auth.signIn') }}</Button>
        </RouterLink>
      </div>
    </div>
  </div>
</template>
