import { defineStore } from 'pinia'
import { ref, computed, watch } from 'vue'
import { contactsService, messagesService } from '@/services/api'
import { unwrapResponse } from '@/lib/api-utils'

// Phones are stored without leading + or whitespace (see CreateContact in
// internal/handlers/contacts.go). Strip them from a digit-only query so a user
// typing "+91 98765 43210" still matches a stored "919876543210" via the
// server's substring LIKE.
function normalizeContactSearch(raw: string): string {
  const trimmed = raw.trim().replace(/^\+/, '')
  if (trimmed && /^[\d\s+()-]+$/.test(trimmed)) {
    return trimmed.replace(/[\s+()-]/g, '')
  }
  return trimmed
}

export interface Contact {
  id: string
  phone_number: string
  name: string
  profile_name?: string
  avatar_url?: string
  status: string
  tags: string[]
  metadata: Record<string, any>
  last_message_at?: string
  last_inbound_at?: string
  service_window_open?: boolean
  unread_count: number
  assigned_user_id?: string
  whatsapp_account?: string
  marketing_opt_out?: boolean
  /** Custom field values keyed by field key (plan 01). */
  fields?: Record<string, any>
  created_at: string
  updated_at: string
}

export interface ReplyPreview {
  id: string
  content: any
  message_type: string
  direction: 'incoming' | 'outgoing'
}

export interface Reaction {
  emoji: string
  from_phone?: string
  from_user?: string
}

export interface Message {
  id: string
  contact_id: string
  direction: 'incoming' | 'outgoing'
  message_type: string
  content: any
  media_url?: string
  media_mime_type?: string
  media_filename?: string
  interactive_data?: {
    type?: string
    body?: string
    buttons?: Array<{
      type?: string
      reply?: { id: string; title: string }
      id?: string
      title?: string
    }>
    rows?: Array<{
      id?: string
      title?: string
    }>
  }
  status: string
  wamid?: string
  error_message?: string
  is_reply?: boolean
  reply_to_message_id?: string
  reply_to_message?: ReplyPreview
  reactions?: Reaction[]
  whatsapp_account?: string
  created_at: string
  updated_at: string
}

export const useContactsStore = defineStore('contacts', () => {
  const contacts = ref<Contact[]>([])
  const currentContact = ref<Contact | null>(null)
  const messages = ref<Message[]>([])
  const isLoading = ref(false)
  const isLoadingMessages = ref(false)
  const isLoadingOlderMessages = ref(false)
  const hasMoreMessages = ref(false)
  const searchQuery = ref('')
  const selectedTags = ref<string[]>([])
  const replyingTo = ref<Message | null>(null)
  const accountFilter = ref<string | null>(null)

  // Contacts pagination
  const contactsPage = ref(1)
  const contactsLimit = ref(50)
  const contactsTotal = ref(0)
  const isLoadingMoreContacts = ref(false)
  const hasMoreContacts = computed(() => contacts.value.length < contactsTotal.value)

  // Search is now driven server-side via fetchContacts({ search }), so the
  // visible list is whatever the server returned — no extra local filtering.
  const filteredContacts = computed(() => contacts.value)

  const sortedContacts = computed(() => {
    return [...filteredContacts.value].sort((a, b) => {
      const dateA = a.last_message_at ? new Date(a.last_message_at).getTime() : 0
      const dateB = b.last_message_at ? new Date(b.last_message_at).getTime() : 0
      return dateB - dateA
    })
  })

  // Request sequencing for the list (review FE-03). Every list load bumps
  // `listSeq` and aborts the one before; a response is written only if it is
  // still the newest, so a slow "jo" can't overwrite the results for "john",
  // and loadMoreContacts can't append page 2 of an old search to new results.
  let listSeq = 0
  let listController: AbortController | null = null

  /**
   * Loads page 1 of the inbox list. With no `search` given it uses the
   * store's current search, so a reconnect or merge refresh keeps the filter
   * the agent is looking at (review FE-04).
   */
  async function fetchContacts(params?: { search?: string; page?: number; limit?: number; tags?: string }) {
    const seq = ++listSeq
    listController?.abort()
    const controller = new AbortController()
    listController = controller
    isLoading.value = true
    try {
      const tagsParam = selectedTags.value.length > 0 ? selectedTags.value.join(',') : undefined
      const search = params && 'search' in params
        ? params.search
        : normalizeContactSearch(searchQuery.value) || undefined
      const response = await contactsService.list({
        page: 1,
        limit: contactsLimit.value,
        tags: tagsParam,
        ...params,
        search
      }, { signal: controller.signal })
      if (seq !== listSeq) return
      // API returns { status: "success", data: { contacts: [...], total: number } }
      const data = unwrapResponse<{ contacts?: Contact[]; total?: number }>(response)
      contacts.value = data.contacts || []
      contactsTotal.value = data.total ?? contacts.value.length
      contactsPage.value = 1
    } catch (error) {
      if (seq !== listSeq || controller.signal.aborted) return
      console.error('Failed to fetch contacts:', error)
    } finally {
      if (seq === listSeq) {
        isLoading.value = false
        listController = null
      }
    }
  }

  // UUID_RE guards the one place a WebSocket payload reaches a request URL.
  const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

  // refreshContactRow reloads one row instead of the whole list (plan 10, S10).
  //
  // Every inbound message used to call fetchContacts(), which refetches page 1
  // and replaces the array. An agent who had scrolled the inbox was thrown back
  // to the top each time a message arrived anywhere in the org, and a busy
  // account refetched the entire list per message.
  //
  // Only a new message moves the row to the top (review FE-05): editing a
  // contact's fields or a conversation's status is not new activity, and
  // reordering the inbox under the agent for it made rows jump around.
  async function refreshContactRow(id: string, options: { moveToTop?: boolean } = {}) {
    if (!UUID_RE.test(id)) return
    const seq = listSeq
    try {
      const response = await contactsService.get(id)
      const data = unwrapResponse<Contact>(response)
      if (!data?.id) return

      if (currentContact.value?.id === data.id) {
        currentContact.value = { ...currentContact.value, ...data }
      }

      const index = contacts.value.findIndex(c => c.id === data.id)
      if (index >= 0 && !options.moveToTop) {
        contacts.value.splice(index, 1, data)
        return
      }
      // A list reload started meanwhile: let it place the row.
      if (seq !== listSeq) return
      if (index >= 0) {
        contacts.value.splice(index, 1)
      } else {
        // A row that is not in the list yet may simply not belong in the
        // current view. Inserting it anyway would show a contact the filter
        // excludes, so only an unfiltered list takes new arrivals.
        const filtered = selectedTags.value.length > 0 || normalizeContactSearch(searchQuery.value) !== ''
        if (filtered) return
        contactsTotal.value += 1
      }

      // The inbox is ordered by most recent activity, and a new message is the
      // most recent activity there is.
      contacts.value = [data, ...contacts.value]
    } catch {
      // Non-critical: the next full refresh reconciles.
    }
  }

  async function loadMoreContacts() {
    if (isLoadingMoreContacts.value || !hasMoreContacts.value) return

    isLoadingMoreContacts.value = true
    const seq = listSeq
    try {
      const nextPage = contactsPage.value + 1
      const tagsParam = selectedTags.value.length > 0 ? selectedTags.value.join(',') : undefined
      const search = normalizeContactSearch(searchQuery.value) || undefined
      const response = await contactsService.list({
        page: nextPage,
        limit: contactsLimit.value,
        tags: tagsParam,
        search
      })
      // The list was reloaded (new search, new tags) while this page was in
      // flight: it belongs to the old list, so drop it.
      if (seq !== listSeq) return
      const data = unwrapResponse<{ contacts?: Contact[]; total?: number }>(response)
      const newContacts = data.contacts || []

      if (newContacts.length > 0) {
        // Append new contacts, avoiding duplicates
        const existingIds = new Set(contacts.value.map(c => c.id))
        const uniqueNew = newContacts.filter((c: Contact) => !existingIds.has(c.id))
        contacts.value = [...contacts.value, ...uniqueNew]
        contactsPage.value = nextPage
      }
      contactsTotal.value = data.total ?? contactsTotal.value
    } catch (error) {
      console.error('Failed to load more contacts:', error)
    } finally {
      isLoadingMoreContacts.value = false
    }
  }

  // Selection sequencing (review FE-01): switching chats quickly must never
  // leave chat A's contact or messages under chat B's header.
  let contactSeq = 0
  let messagesSeq = 0
  let messagesController: AbortController | null = null
  /** The contact whose messages are (or are being) loaded into `messages`. */
  let messagesContactId: string | null = null

  /**
   * Loads one contact and makes it current. Returns null, without touching
   * `currentContact`, if a newer fetchContact started meanwhile.
   */
  async function fetchContact(id: string) {
    const seq = ++contactSeq
    try {
      const response = await contactsService.get(id)
      // API returns { status: "success", data: { ... } }
      const data = unwrapResponse<Contact>(response)
      if (seq !== contactSeq) return null
      currentContact.value = data
      return data
    } catch (error) {
      if (seq !== contactSeq) return null
      console.error('Failed to fetch contact:', error)
      return null
    }
  }

  /** True while `contactId` is the contact whose messages are on screen. */
  function isMessagesFor(contactId: string) {
    return messagesContactId === contactId
  }

  async function fetchMessages(
    contactId: string,
    params?: { page?: number; limit?: number; account?: string; around?: string }
  ) {
    const seq = ++messagesSeq
    messagesController?.abort()
    const controller = new AbortController()
    messagesController = controller
    messagesContactId = contactId
    isLoadingMessages.value = true
    // Drop the previous contact's messages immediately so the list doesn't show
    // stale content under the new contact's header while the fetch is in flight.
    messages.value = []
    hasMoreMessages.value = false
    try {
      const response = await messagesService.list(contactId, params, { signal: controller.signal })
      if (seq !== messagesSeq) return
      // API returns { status: "success", data: { messages: [...], has_more: boolean } }
      const data = unwrapResponse<{ messages?: Message[]; has_more?: boolean }>(response)
      messages.value = data.messages || []
      hasMoreMessages.value = data.has_more === true
    } catch (error) {
      if (seq !== messagesSeq || controller.signal.aborted) return
      console.error('Failed to fetch messages:', error)
    } finally {
      if (seq === messagesSeq) {
        isLoadingMessages.value = false
        messagesController = null
      }
    }
  }

  async function fetchOlderMessages(contactId: string, account?: string) {
    if (isLoadingOlderMessages.value || !hasMoreMessages.value || messages.value.length === 0) {
      return
    }

    // Older pages are only ever for the conversation on screen.
    if (!isMessagesFor(contactId)) return

    isLoadingOlderMessages.value = true
    const seq = messagesSeq
    try {
      // Get the oldest message ID for cursor-based pagination
      const oldestMessageId = messages.value[0].id
      const response = await messagesService.list(contactId, { before_id: oldestMessageId, account })
      // Another chat was opened (or this one reloaded) while this was in
      // flight; prepending now would mix two conversations.
      if (seq !== messagesSeq || !isMessagesFor(contactId)) return
      const data = unwrapResponse<{ messages?: Message[]; has_more?: boolean }>(response)
      const olderMessages = data.messages || []

      if (olderMessages.length > 0) {
        // Prepend older messages (they come in chronological order, oldest first)
        messages.value = [...olderMessages, ...messages.value]
      }
      hasMoreMessages.value = data.has_more === true
    } catch (error) {
      console.error('Failed to fetch older messages:', error)
    } finally {
      isLoadingOlderMessages.value = false
    }
  }

  async function sendMessage(
    contactId: string,
    type: string,
    content: any,
    replyToMessageId?: string,
    whatsappAccount?: string,
    extra?: { interactive?: Parameters<typeof messagesService.send>[1]['interactive'] },
  ) {
    try {
      const response = await messagesService.send(contactId, {
        type,
        content,
        reply_to_message_id: replyToMessageId,
        whatsapp_account: whatsappAccount,
        ...(extra?.interactive ? { interactive: extra.interactive } : {}),
      })
      // API returns { status: "success", data: { ... } }
      const newMessage = unwrapResponse<Message>(response)
      // Use addMessage which has duplicate checking (WebSocket may also broadcast this)
      addMessage(newMessage)

      return newMessage
    } catch (error) {
      console.error('Failed to send message:', error)
      throw error
    }
  }

  async function sendTemplate(
    contactId: string,
    templateName: string,
    templateParams?: Record<string, string>,
    accountName?: string,
    headerFile?: File,
    buttonParams?: Record<string, string>,
    headerParams?: Record<string, string>
  ) {
    try {
      const response = await messagesService.sendTemplate(contactId, {
        template_name: templateName,
        template_params: templateParams,
        header_params: headerParams,
        button_params: buttonParams,
        account_name: accountName
      }, headerFile)
      const data = unwrapResponse<Message>(response)
      // Use addMessage which has duplicate checking (WebSocket may also broadcast this)
      addMessage(data)
      return data
    } catch (error) {
      console.error('Failed to send template:', error)
      throw error
    }
  }

  function setReplyingTo(message: Message | null) {
    replyingTo.value = message
  }

  function clearReplyingTo() {
    replyingTo.value = null
  }

  function addMessage(message: Message) {
    // Update contact metadata regardless of account filter
    const contact = contacts.value.find(c => c.id === message.contact_id)
    if (contact) {
      contact.last_message_at = message.created_at
      if (message.direction === 'incoming') {
        contact.unread_count++
        contact.last_inbound_at = message.created_at
        contact.service_window_open = true
      }
    }
    // Also update currentContact if it matches
    if (currentContact.value && currentContact.value.id === message.contact_id && message.direction === 'incoming') {
      currentContact.value.last_inbound_at = message.created_at
      currentContact.value.service_window_open = true
    }

    // Skip adding to messages array if account filter is active and doesn't match
    if (accountFilter.value && message.whatsapp_account && message.whatsapp_account !== accountFilter.value) {
      return
    }

    // Check if message already exists
    const exists = messages.value.some(m => m.id === message.id)
    if (!exists) {
      messages.value.push(message)
    }
  }

  function updateMessageStatus(messageId: string, status: string, errorMessage?: string) {
    const index = messages.value.findIndex(m => m.id === messageId)
    if (index !== -1) {
      messages.value[index] = {
        ...messages.value[index],
        status,
        ...(errorMessage ? { error_message: errorMessage } : {})
      }
    }
  }

  function setCurrentContact(contact: Contact | null) {
    currentContact.value = contact
    replyingTo.value = null // Clear reply state when switching contacts
    if (contact) {
      contact.unread_count = 0
    }
  }

  function setAccountFilter(account: string | null) {
    accountFilter.value = account
  }

  function clearMessages() {
    // Any load still in flight belongs to a chat that is no longer open.
    messagesSeq++
    messagesController?.abort()
    messagesController = null
    messagesContactId = null
    isLoadingMessages.value = false
    messages.value = []
    hasMoreMessages.value = false
    accountFilter.value = null
  }

  function updateMessageReactions(messageId: string, reactions: Reaction[]) {
    const message = messages.value.find(m => m.id === messageId)
    if (message) {
      message.reactions = reactions
    }
  }

  function updateContactTags(contactId: string, tags: string[]) {
    // Update in contacts list
    const contact = contacts.value.find(c => c.id === contactId)
    if (contact) {
      contact.tags = tags
    }
    // Update current contact if it matches
    if (currentContact.value?.id === contactId) {
      currentContact.value = { ...currentContact.value, tags }
    }
  }

  // Debounce server-side search so each keystroke doesn't fire a request.
  let searchDebounceHandle: ReturnType<typeof setTimeout> | null = null
  watch(searchQuery, (query) => {
    if (searchDebounceHandle) clearTimeout(searchDebounceHandle)
    searchDebounceHandle = setTimeout(() => {
      const search = normalizeContactSearch(query) || undefined
      fetchContacts({ search })
    }, 300)
  })

  return {
    contacts,
    currentContact,
    messages,
    isLoading,
    isLoadingMessages,
    isLoadingOlderMessages,
    hasMoreMessages,
    searchQuery,
    selectedTags,
    replyingTo,
    filteredContacts,
    sortedContacts,
    // Contacts pagination
    contactsTotal,
    hasMoreContacts,
    isLoadingMoreContacts,
    fetchContacts,
    refreshContactRow,
    loadMoreContacts,
    // Other
    fetchContact,
    isMessagesFor,
    fetchMessages,
    fetchOlderMessages,
    sendMessage,
    sendTemplate,
    addMessage,
    updateMessageStatus,
    setCurrentContact,
    clearMessages,
    setAccountFilter,
    setReplyingTo,
    clearReplyingTo,
    updateMessageReactions,
    updateContactTags
  }
})
