import { useContactsStore } from '@/stores/contacts'
import { useTransfersStore } from '@/stores/transfers'
import { useCallingStore } from '@/stores/calling'
import { useAuthStore } from '@/stores/auth'
import { useNotesStore } from '@/stores/notes'
import { contactsService } from '@/services/api'
import { toast } from 'vue-sonner'
import router from '@/router'

// Notification sound
let notificationSound: HTMLAudioElement | null = null

function playNotificationSound() {
  if (!notificationSound) {
    notificationSound = new Audio('/notification.mp3')
    notificationSound.volume = 0.5
  }
  notificationSound.currentTime = 0
  notificationSound.play().catch(() => {
    // Ignore autoplay errors (browser may block until user interaction)
  })
}

// Show toast notification with click handler
function showNotification(title: string, body: string, contactId: string) {
  toast.info(title, {
    description: body,
    duration: 5000,
    action: {
      label: 'View',
      onClick: () => {
        router.push(`/inbox/${contactId}`)
      },
      actionButtonStyle: {
        background: 'transparent',
        border: '1px solid #e5e7eb',
        color: '#3b82f6',
        fontWeight: '500'
      }
    }
  })
}

// WebSocket message types
const WS_TYPE_AUTH = 'auth'
const WS_TYPE_NEW_MESSAGE = 'new_message'
const WS_TYPE_STATUS_UPDATE = 'status_update'
const WS_TYPE_SET_CONTACT = 'set_contact'
const WS_TYPE_SUBSCRIBE = 'subscribe'
const WS_TYPE_UNSUBSCRIBE = 'unsubscribe'
// Events that carry ids and non-sensitive fields; the client refetches details
// with its own permissions (plan 10, S10).
const WS_TYPE_CONTACT_UPDATED = 'contact_updated'
const WS_TYPE_CONTACT_MERGED = 'contact_merged'
const WS_TYPE_CONVERSATION_UPDATED = 'conversation_updated'
const WS_TYPE_TASK_UPDATED = 'task_updated'
const WS_TYPE_CUSTOM_FIELDS_UPDATED = 'custom_fields_updated'
const WS_TYPE_RESYNC_REQUIRED = 'resync_required'
const WS_TYPE_PING = 'ping'
const WS_TYPE_PONG = 'pong'

// Reaction types
const WS_TYPE_REACTION_UPDATE = 'reaction_update'

// Agent transfer types
const WS_TYPE_AGENT_TRANSFER = 'agent_transfer'
const WS_TYPE_AGENT_TRANSFER_RESUME = 'agent_transfer_resume'
const WS_TYPE_AGENT_TRANSFER_ASSIGN = 'agent_transfer_assign'
const WS_TYPE_TRANSFER_ESCALATION = 'transfer_escalation'

// Campaign types
const WS_TYPE_CAMPAIGN_STATS_UPDATE = 'campaign_stats_update'

// Permission types
const WS_TYPE_PERMISSIONS_UPDATED = 'permissions_updated'

// Call types
const WS_TYPE_CALL_INCOMING = 'call_incoming'
const WS_TYPE_CALL_ANSWERED = 'call_answered'
const WS_TYPE_CALL_ENDED = 'call_ended'

// Call transfer types
const WS_TYPE_CALL_TRANSFER_WAITING = 'call_transfer_waiting'
const WS_TYPE_CALL_TRANSFER_CONNECTED = 'call_transfer_connected'
const WS_TYPE_CALL_TRANSFER_COMPLETED = 'call_transfer_completed'
const WS_TYPE_CALL_TRANSFER_ABANDONED = 'call_transfer_abandoned'
const WS_TYPE_CALL_TRANSFER_NO_ANSWER = 'call_transfer_no_answer'

// Outgoing call types
const WS_TYPE_OUTGOING_CALL_INITIATED = 'outgoing_call_initiated'
const WS_TYPE_OUTGOING_CALL_RINGING = 'outgoing_call_ringing'
const WS_TYPE_OUTGOING_CALL_ANSWERED = 'outgoing_call_answered'
const WS_TYPE_OUTGOING_CALL_REJECTED = 'outgoing_call_rejected'
const WS_TYPE_OUTGOING_CALL_ENDED = 'outgoing_call_ended'

// Conversation note types
const WS_TYPE_CONVERSATION_NOTE_CREATED = 'conversation_note_created'
const WS_TYPE_CONVERSATION_NOTE_UPDATED = 'conversation_note_updated'
const WS_TYPE_CONVERSATION_NOTE_DELETED = 'conversation_note_deleted'
const WS_TYPE_DEAL_UPDATED = 'deal_updated'

interface WSMessage {
  type: string
  payload: any
}

class WebSocketService {
  private ws: WebSocket | null = null
  private isConnecting = false
  private reconnectAttempts = 0
  private reconnectDelay = 1000
  private maxReconnectDelay = 30000
  private reconnectTimer: number | null = null
  private intentionalClose = false
  private lifecycleListenersInstalled = false
  private pingInterval: number | null = null
  private isConnected = false
  private hasConnectedBefore = false
  private campaignStatsCallbacks: ((payload: any) => void)[] = []

  // Generic per-type subscribers. Views that only need to know "something
  // changed, refetch" should not each require their own handler method and
  // their own case in the switch below.
  private listeners = new Map<string, Set<(payload: any) => void>>()
  private getTokenFn: (() => Promise<string | null>) | null = null

  async connect(getToken?: () => Promise<string | null>) {
    // isConnecting covers the async token-fetch window below, during which
    // this.ws still holds the previous (closed) socket: on a device wake,
    // visibilitychange/online/pageshow and a pending backoff timer can all
    // call connect() near-simultaneously, and a readyState-only check would
    // let each of them open its own socket and fork the retry into parallel
    // backoff chains.
    if (
      this.isConnecting ||
      this.ws?.readyState === WebSocket.OPEN ||
      this.ws?.readyState === WebSocket.CONNECTING
    ) {
      return
    }
    this.isConnecting = true

    this.intentionalClose = false
    this.installLifecycleListeners()

    // Store the token function for reconnects
    if (getToken) {
      this.getTokenFn = getToken
    }

    // Get a fresh short-lived WS token. A rejecting getTokenFn must not escape:
    // this await is outside the try below, so an uncaught rejection would leave
    // isConnecting = true forever and the top-of-function guard would then block
    // every future reconnect — the exact permanent-disconnect state this avoids.
    let token: string | null = null
    try {
      token = this.getTokenFn ? await this.getTokenFn() : null
    } catch {
      token = null
    }
    if (!token) {
      // No socket was created, so no onclose will ever fire: schedule the
      // retry here or the reconnect chain would silently end on a transient
      // token-fetch failure (backoff keeps this cheap if auth truly expired).
      this.isConnecting = false
      this.handleReconnect()
      return
    }

    const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
    const host = window.location.host
    const basePath = ((window as any).__BASE_PATH__ ?? '').replace(/\/$/, '')
    const url = `${protocol}//${host}${basePath}/ws`

    try {
      this.ws = new WebSocket(url)

      this.ws.onopen = () => {
        this.isConnecting = false
        // Send auth message as the first message (token not in URL for security)
        this.send({ type: WS_TYPE_AUTH, payload: { token } })

        const isReconnection = this.hasConnectedBefore
        this.isConnected = true
        this.hasConnectedBefore = true
        this.reconnectAttempts = 0
        this.startPing()
        // The server forgets subscriptions when a socket drops; a view that
        // subscribed once would otherwise sit silent with no way to tell.
        this.resubscribeTopics()

        // Force refresh data after reconnection to sync any missed updates
        if (isReconnection) {
          this.refreshStaleData()
        }
      }

      this.ws.onmessage = (event) => {
        this.handleMessage(event.data)
      }

      this.ws.onclose = () => {
        this.isConnecting = false
        this.isConnected = false
        this.stopPing()
        this.handleReconnect()
      }

      this.ws.onerror = () => {
        // Error handled by onclose
      }
    } catch {
      this.isConnecting = false
      this.handleReconnect()
    }
  }

  disconnect() {
    this.stopPing()
    this.removeLifecycleListeners() // Drop wake listeners; connect() reinstalls on next login.
    this.intentionalClose = true // Prevent reconnect (deliberate close, e.g. logout)
    this.isConnecting = false
    // Cancel any pending backoff: otherwise a timer scheduled before disconnect()
    // still fires connect(), which resets intentionalClose = false and reopens.
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer)
      this.reconnectTimer = null
    }
    if (this.ws) {
      this.ws.close()
      this.ws = null
    }
    this.isConnected = false
    // disconnect() is the end of a session (logout): the next user must not
    // inherit this one's topics or event handlers (review FE-14).
    this.topics.clear()
    this.listeners.clear()
  }

  private handleMessage(data: string) {
    try {
      const message: WSMessage = JSON.parse(data)
      const store = useContactsStore()

      // Generic subscribers first, so a view can watch any type without the
      // service needing to know that view exists.
      this.listeners.get(message.type)?.forEach(callback => callback(message.payload))

      switch (message.type) {
        case WS_TYPE_NEW_MESSAGE:
          this.handleNewMessage(store, message.payload)
          break
        case WS_TYPE_STATUS_UPDATE:
          this.handleStatusUpdate(store, message.payload)
          break
        case WS_TYPE_AGENT_TRANSFER:
          this.handleAgentTransfer(message.payload)
          break
        case WS_TYPE_AGENT_TRANSFER_RESUME:
          this.handleAgentTransferResume(message.payload)
          break
        case WS_TYPE_AGENT_TRANSFER_ASSIGN:
          this.handleAgentTransferAssign(message.payload)
          break
        case WS_TYPE_TRANSFER_ESCALATION:
          this.handleTransferEscalation(message.payload)
          break
        case WS_TYPE_REACTION_UPDATE:
          this.handleReactionUpdate(store, message.payload)
          break
        case WS_TYPE_PONG:
          // Pong received, connection is alive
          break
        case WS_TYPE_CAMPAIGN_STATS_UPDATE:
          this.handleCampaignStatsUpdate(message.payload)
          break
        case WS_TYPE_PERMISSIONS_UPDATED:
          this.handlePermissionsUpdated()
          break
        case WS_TYPE_CALL_INCOMING:
          this.handleCallIncoming(message.payload)
          break
        case WS_TYPE_CALL_ANSWERED:
        case WS_TYPE_CALL_ENDED:
          useCallingStore().handleCallEvent(message.type, message.payload)
          break
        case WS_TYPE_CALL_TRANSFER_WAITING:
          this.handleCallTransferWaiting(message.payload)
          break
        case WS_TYPE_CALL_TRANSFER_CONNECTED:
        case WS_TYPE_CALL_TRANSFER_COMPLETED:
        case WS_TYPE_CALL_TRANSFER_ABANDONED:
        case WS_TYPE_CALL_TRANSFER_NO_ANSWER:
          useCallingStore().handleCallEvent(message.type, message.payload)
          break
        case WS_TYPE_OUTGOING_CALL_INITIATED:
        case WS_TYPE_OUTGOING_CALL_RINGING:
        case WS_TYPE_OUTGOING_CALL_ANSWERED:
        case WS_TYPE_OUTGOING_CALL_REJECTED:
        case WS_TYPE_OUTGOING_CALL_ENDED:
          useCallingStore().handleCallEvent(message.type, message.payload)
          break
        case WS_TYPE_CONVERSATION_NOTE_CREATED:
          useNotesStore().addNote(message.payload)
          break
        case WS_TYPE_CONVERSATION_NOTE_UPDATED:
          useNotesStore().onNoteUpdated(message.payload)
          break
        case WS_TYPE_CONVERSATION_NOTE_DELETED:
          useNotesStore().onNoteDeleted(message.payload.id)
          break
        case WS_TYPE_DEAL_UPDATED:
        case WS_TYPE_TASK_UPDATED:
        case WS_TYPE_CUSTOM_FIELDS_UPDATED:
          // Handled by whichever view is open, through subscribe(). These
          // carry ids only, so the view refetches with its own permissions
          // rather than trusting a payload assembled for somebody else
          // (plan 10, S10).
          break
        case WS_TYPE_CONTACT_UPDATED:
          // One row, not the whole list: refetching everything on every field
          // edit is what made the contacts list flicker.
          if (message.payload?.contact_id) {
            store.refreshContactRow(message.payload.contact_id)
          }
          break
        case WS_TYPE_CONVERSATION_UPDATED:
          if (message.payload?.contact_id) {
            store.refreshContactRow(message.payload.contact_id)
          }
          break
        case WS_TYPE_CONTACT_MERGED:
          // The contact this tab is open on no longer exists as its own
          // record. Staying on a dead URL shows an empty chat with no
          // explanation, so follow the merge.
          this.onContactMerged(message.payload)
          break
        case WS_TYPE_RESYNC_REQUIRED: {
          // The server could not fit a message into our socket buffer and
          // dropped it. Before this notice existed the drop was invisible:
          // the view simply stopped matching the server and stayed wrong
          // until the agent happened to reload (plan 10, S10).
          store.fetchContacts()
          const openContact = store.currentContact
          if (openContact) store.fetchMessages(openContact.id)
          break
        }
        default:
          // Unknown message type, ignore
          break
      }
    } catch {
      // Failed to parse message, ignore
    }
  }

  private handleNewMessage(store: ReturnType<typeof useContactsStore>, payload: any) {
    // Check if this message is for the current contact
    const currentContact = store.currentContact
    const isViewingThisContact = currentContact && payload.contact_id === currentContact.id

    if (isViewingThisContact) {
      // Add message to the store
      store.addMessage({
        id: payload.id,
        contact_id: payload.contact_id,
        direction: payload.direction,
        message_type: payload.message_type,
        content: payload.content,
        media_url: payload.media_url,
        media_mime_type: payload.media_mime_type,
        media_filename: payload.media_filename,
        interactive_data: payload.interactive_data,
        status: payload.status,
        wamid: payload.wamid,
        error_message: payload.error_message,
        is_reply: payload.is_reply,
        reply_to_message_id: payload.reply_to_message_id,
        reply_to_message: payload.reply_to_message,
        reactions: payload.reactions,
        created_at: payload.created_at,
        updated_at: payload.updated_at
      })
    }

    // Show toast notification for incoming messages if:
    // 1. Message is incoming (from customer, not chatbot/agent)
    // 2. Current user is assigned to this contact
    // 3. User has new_message_alerts enabled
    // 4. User is not currently viewing this contact
    if (payload.direction === 'incoming' && !isViewingThisContact) {
      const authStore = useAuthStore()
      const currentUserId = authStore.user?.id
      const settings = authStore.userSettings

      // The toast belongs to whoever is handling the conversation, not to
      // whoever owns the contact record (plan 10, S10). An owner is a
      // relationship, often a salesperson; the person who needs to know a
      // reply just landed is the agent the conversation is assigned to. Owner
      // is the fallback for conversations nobody has taken.
      const handlerId = payload.conversation_assignee_id || payload.assigned_user_id
      const isAssignedToUser = handlerId === currentUserId

      // Check if new message alerts are enabled (default to true if not set)
      const alertsEnabled = settings.new_message_alerts !== false

      if (isAssignedToUser && alertsEnabled) {
        const senderName = payload.profile_name || 'Unknown'
        const messagePreview = payload.content?.body || 'New message'
        const preview = messagePreview.length > 50
          ? messagePreview.substring(0, 50) + '...'
          : messagePreview
        const contactId = payload.contact_id

        // Play notification sound and show browser notification
        playNotificationSound()
        showNotification(senderName, preview, contactId)
      }
    }

    // If the user is actively viewing this contact, mark messages read on
    // the server before refetching so the unread badge stays at zero
    // (otherwise the new message comes back as unread and the sidebar flashes
    // a count for a chat that's already open). See issue #280.
    // Use currentContact.id (already validated, from our /contacts response)
    // rather than the WS payload value to avoid pushing untrusted data into
    // a request URL.
    // Skip the call when the message already arrived as 'read' — the backend
    // pre-marks chatbot-handled messages at save time, and re-marking just
    // touches DB rows that are already in the right state.
    // Also skip when the agent isn't actually looking — that includes both
    // tab-hidden (different browser tab) and window-unfocused (browser is
    // visible but agent is in another OS window). Firing markRead in those
    // cases would send a WhatsApp read receipt to the customer (blue ticks)
    // for a message no one has read. The mark fires when the user comes
    // back instead (handled in ChatView's focus/visibility listeners).
    const alreadyRead = payload.status === 'read'
    const userActive = typeof document === 'undefined'
      || (document.visibilityState === 'visible' && document.hasFocus())
    if (isViewingThisContact && currentContact && payload.direction === 'incoming' && !alreadyRead && userActive) {
      contactsService.markRead(currentContact.id)
        .catch(() => { /* non-critical, will resync on next chat-open */ })
        .finally(() => store.refreshContactRow(payload.contact_id, { moveToTop: true }))
    } else {
      // One row, not the whole list (plan 10, S10). fetchContacts() refetches
      // page 1 and replaces the array, so an agent who had scrolled the inbox
      // was thrown back to the top every time any message arrived.
      store.refreshContactRow(payload.contact_id, { moveToTop: true })
    }
  }

  private handleStatusUpdate(store: ReturnType<typeof useContactsStore>, payload: any) {
    store.updateMessageStatus(payload.message_id, payload.status, payload.error_message)
  }

  private handleReactionUpdate(store: ReturnType<typeof useContactsStore>, payload: any) {
    // Update the message reactions if we're viewing the contact
    const currentContact = store.currentContact
    if (currentContact && payload.contact_id === currentContact.id) {
      store.updateMessageReactions(payload.message_id, payload.reactions)
    }
  }

  private handleAgentTransfer(payload: any) {
    const transfersStore = useTransfersStore()
    const authStore = useAuthStore()

    // Add transfer to store with default SLA values
    transfersStore.addTransfer({
      id: payload.id,
      contact_id: payload.contact_id,
      contact_name: payload.contact_name || payload.phone_number,
      phone_number: payload.phone_number,
      whatsapp_account: payload.whatsapp_account,
      status: payload.status,
      source: payload.source || 'manual',
      agent_id: payload.agent_id,
      team_id: payload.team_id,
      notes: payload.notes,
      transferred_at: payload.transferred_at,
      // Default SLA values - will be updated on next fetch
      sla_breached: false,
      escalation_level: 0
    })

    // Refresh to get complete data including SLA fields
    transfersStore.fetchTransfers({ status: 'active' })

    // Toast only the assigned agent — managers/admins get notification noise
    // for every transfer in the org otherwise. They can keep the Transfers
    // page open if they want live updates.
    const currentUserId = authStore.user?.id
    const isAssignedToMe = payload.agent_id === currentUserId

    if (isAssignedToMe) {
      const contactName = payload.contact_name || payload.phone_number
      toast.info('New Transfer', {
        description: `${contactName} has been transferred to ${isAssignedToMe ? 'you' : 'agent queue'}`,
        duration: 5000,
        action: {
          label: 'View',
          onClick: () => router.push('/chatbot/transfers')
        }
      })
    }
  }

  private handleAgentTransferResume(payload: any) {
    const transfersStore = useTransfersStore()

    const updated = transfersStore.updateTransfer(payload.id, {
      status: payload.status,
      resumed_at: payload.resumed_at,
      resumed_by: payload.resumed_by
    })

    // If transfer wasn't found in store, refresh to get latest data
    if (!updated) {
      transfersStore.fetchTransfers()
    }
  }

  private handleAgentTransferAssign(payload: any) {
    const transfersStore = useTransfersStore()
    const authStore = useAuthStore()

    // Try to update existing transfer
    transfersStore.updateTransfer(payload.id, {
      agent_id: payload.agent_id,
      team_id: payload.team_id
    })

    // Always refresh to ensure UI is in sync (queue counts, etc.)
    transfersStore.fetchTransfers()

    // Notify if assigned to current user
    const currentUserId = authStore.user?.id
    if (payload.agent_id === currentUserId) {
      toast.info('Transfer Assigned', {
        description: 'A transfer has been assigned to you',
        duration: 5000,
        action: {
          label: 'View',
          onClick: () => router.push('/chatbot/transfers')
        }
      })
    }
  }

  private handleTransferEscalation(payload: any) {
    const authStore = useAuthStore()
    const currentUserId = authStore.user?.id

    // Check if current user should be notified
    const notifyIds: string[] = payload.escalation_notify_ids || []
    const shouldNotify = notifyIds.includes(currentUserId || '')

    // Trust the backend's escalation_notify_ids list — it already includes
    // the right people per the escalation rules. Don't broadcast to every
    // manager too; that's just noise and risks burying real alerts.
    if (shouldNotify) {
      const levelName = payload.level_name === 'critical' ? 'Critical' : 'Warning'
      const contactName = payload.contact_name || payload.phone_number

      // Play notification sound
      playNotificationSound()

      // Show urgent toast
      toast.warning(`SLA Escalation: ${levelName}`, {
        description: `${contactName} has been waiting since ${new Date(payload.waiting_since).toLocaleTimeString()}`,
        duration: 10000,
        action: {
          label: 'View',
          onClick: () => router.push('/chatbot/transfers')
        }
      })
    }
  }

  private handleCallIncoming(payload: any) {
    const callingStore = useCallingStore()
    callingStore.handleCallEvent('call_incoming', payload)

    const contactName = payload.caller_phone || 'Unknown'
    playNotificationSound()
    toast.info('Incoming Call', {
      description: `Call from ${contactName}`,
      duration: 5000,
      action: {
        label: 'View',
        onClick: () => router.push('/calling/logs')
      }
    })
  }

  private handleCallTransferWaiting(payload: any) {
    const callingStore = useCallingStore()
    callingStore.handleCallEvent('call_transfer_waiting', payload)

    const contactName = payload.caller_phone || 'Unknown'
    playNotificationSound()
    toast.info('Incoming Call Transfer', {
      description: `Call from ${contactName} waiting for an agent`,
      duration: 10000,
      action: {
        label: 'Accept',
        onClick: () => {
          router.push('/calling/transfers')
        }
      }
    })
  }

  private handleCampaignStatsUpdate(payload: any) {
    // Notify all registered callbacks
    this.campaignStatsCallbacks.forEach(callback => callback(payload))
  }

  private async handlePermissionsUpdated() {
    const authStore = useAuthStore()

    // Refresh user data from server
    const success = await authStore.refreshUserData()

    if (success) {
      toast.info('Permissions Updated', {
        description: 'Your permissions have been updated. The page will refresh.',
        duration: 3000
      })

      // Reload the page after a short delay to apply new permissions
      setTimeout(() => {
        window.location.reload()
      }, 1500)
    }
  }

  /**
   * subscribe listens for one message type and returns its own unsubscribe,
   * so a component can drop the listener in onUnmounted without bookkeeping.
   */
  subscribe(type: string, callback: (payload: any) => void): () => void {
    let set = this.listeners.get(type)
    if (!set) {
      set = new Set()
      this.listeners.set(type, set)
    }
    set.add(callback)

    return () => {
      const current = this.listeners.get(type)
      if (!current) return
      current.delete(callback)
      if (current.size === 0) this.listeners.delete(type)
    }
  }

  onCampaignStatsUpdate(callback: (payload: any) => void) {
    this.campaignStatsCallbacks.push(callback)
    // Return unsubscribe function
    return () => {
      const index = this.campaignStatsCallbacks.indexOf(callback)
      if (index > -1) {
        this.campaignStatsCallbacks.splice(index, 1)
      }
    }
  }

  // Reconnection must not outlive the session: logout is a client-side nav, so
  // this singleton and its backoff timer survive it. Without this gate, once the
  // socket closes post-logout the token fetch returns null (401) and — with the
  // uncapped retry — reschedules forever, polling the WS-token endpoint on a 401
  // loop. isAuthenticated() distinguishes "session gone" (stop) from a transient
  // token-fetch failure while still logged in (keep retrying). Guarded because
  // this may run before Pinia is ready; treat "unknown" as unauthenticated.
  private isAuthenticated(): boolean {
    try {
      return useAuthStore().isAuthenticated
    } catch {
      return false
    }
  }

  private handleReconnect() {
    if (this.intentionalClose || !this.isAuthenticated()) {
      return
    }

    // Never give up: mobile browsers freeze background tabs for arbitrarily
    // long, so a retry cap would leave the app permanently disconnected.
    // Exponential backoff capped at maxReconnectDelay keeps retries cheap.
    this.reconnectAttempts++
    const delay = Math.min(
      this.reconnectDelay * Math.pow(2, Math.min(this.reconnectAttempts - 1, 10)),
      this.maxReconnectDelay
    )

    // Track the pending timer so disconnect() can cancel it; clear any prior one
    // so overlapping triggers can't stack multiple backoff chains.
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer)
    }
    this.reconnectTimer = window.setTimeout(() => {
      this.reconnectTimer = null
      this.connect()
    }, delay)
  }

  private reconnectIfDead() {
    if (this.intentionalClose || !this.isAuthenticated()) {
      return
    }
    const state = this.ws?.readyState
    if (state !== WebSocket.OPEN && state !== WebSocket.CONNECTING) {
      this.reconnectAttempts = 0
      this.connect()
    }
  }

  // Stable handler references so removeLifecycleListeners() can detach them;
  // an inline arrow would be a new function each call and impossible to remove.
  private onVisibilityChange = () => {
    if (document.visibilityState === 'visible') {
      this.reconnectIfDead()
    }
  }
  private onWake = () => {
    this.reconnectIfDead()
  }

  // Reconnect immediately when the device wakes up: phones freeze background
  // tabs (killing the socket and throttling timers), so waiting for the next
  // backoff tick would leave the agent minutes behind after unlocking.
  private installLifecycleListeners() {
    if (this.lifecycleListenersInstalled) {
      return
    }
    this.lifecycleListenersInstalled = true

    document.addEventListener('visibilitychange', this.onVisibilityChange)
    window.addEventListener('online', this.onWake)
    window.addEventListener('pageshow', this.onWake)
  }

  private removeLifecycleListeners() {
    if (!this.lifecycleListenersInstalled) {
      return
    }
    this.lifecycleListenersInstalled = false

    document.removeEventListener('visibilitychange', this.onVisibilityChange)
    window.removeEventListener('online', this.onWake)
    window.removeEventListener('pageshow', this.onWake)
  }

  setCurrentContact(contactId: string | null) {
    this.send({
      type: WS_TYPE_SET_CONTACT,
      payload: { contact_id: contactId || '' }
    })
  }

  /**
   * Topics this connection is watching (plan 10, S10).
   *
   * Held so a reconnect can restore them: the server forgets everything when
   * the socket drops, and a view that subscribed once would then sit silent
   * with no way to know it had stopped receiving anything.
   */
  private topics = new Map<string, number>()

  /**
   * Watch one or more topics — `contact:<id>`, `conversation:<id>`,
   * `board:<pipelineId>`.
   *
   * Returns an unsubscribe function, so a component can clean up on unmount
   * without tracking what it asked for.
   */
  subscribeTopics(topics: string[]): () => void {
    // Reference-counted (review FE-14): two components watching the same topic
    // each hold a count, and the topic is only dropped when both let go.
    const mine = [...new Set(topics.filter(Boolean))]
    const added: string[] = []
    for (const topic of mine) {
      const count = this.topics.get(topic) ?? 0
      this.topics.set(topic, count + 1)
      if (count === 0) added.push(topic)
    }
    if (added.length) {
      this.send({ type: WS_TYPE_SUBSCRIBE, payload: { topics: added } })
    }
    let released = false
    return () => {
      if (released) return
      released = true
      this.releaseTopics(mine)
    }
  }

  private releaseTopics(topics: string[]) {
    const removed: string[] = []
    for (const topic of topics) {
      const count = this.topics.get(topic)
      if (count === undefined) continue
      if (count <= 1) {
        this.topics.delete(topic)
        removed.push(topic)
      } else {
        this.topics.set(topic, count - 1)
      }
    }
    if (removed.length) {
      this.send({ type: WS_TYPE_UNSUBSCRIBE, payload: { topics: removed } })
    }
  }

  /** Drops topics outright, whoever subscribed (e.g. a contact merged away). */
  unsubscribeTopics(topics: string[]) {
    const removed = topics.filter(t => this.topics.delete(t))
    if (removed.length) {
      this.send({ type: WS_TYPE_UNSUBSCRIBE, payload: { topics: removed } })
    }
  }

  /** Topics currently watched and how many subscribers hold each. */
  topicCounts(): ReadonlyMap<string, number> {
    return this.topics
  }

  /** Re-send the current subscriptions after a reconnect. */
  private resubscribeTopics() {
    if (this.topics.size) {
      this.send({ type: WS_TYPE_SUBSCRIBE, payload: { topics: [...this.topics.keys()] } })
    }
  }

  /**
   * Follow a merge to the surviving contact.
   *
   * A tab left open on the secondary shows an empty chat with no explanation
   * once the records are joined. Redirecting keeps the agent with the
   * conversation they were actually having.
   */
  private onContactMerged(payload: { primary_contact_id?: string; secondary_contact_id?: string }) {
    const store = useContactsStore()
    const survivor = payload?.primary_contact_id
    const merged = payload?.secondary_contact_id
    if (!survivor || !merged) return

    this.unsubscribeTopics([`contact:${merged}`])
    if (store.currentContact?.id === merged) {
      // Clear first: leaving the dead record selected would have the chat
      // render against a contact that no longer exists while the list reloads.
      store.setCurrentContact(null)
      store.refreshContactRow(survivor)
      void router.push({ name: 'chat-conversation', params: { contactId: survivor } })
    }
    store.fetchContacts()
  }

  private send(message: WSMessage) {
    if (this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify(message))
    }
  }

  private startPing() {
    this.stopPing()
    this.pingInterval = window.setInterval(() => {
      this.send({ type: WS_TYPE_PING, payload: {} })
    }, 30000) // Ping every 30 seconds
  }

  private stopPing() {
    if (this.pingInterval) {
      clearInterval(this.pingInterval)
      this.pingInterval = null
    }
  }

  private refreshStaleData() {
    // Refresh contacts list
    const contactsStore = useContactsStore()
    contactsStore.fetchContacts()

    // Refresh transfers
    const transfersStore = useTransfersStore()
    transfersStore.fetchTransfers()

    // Show subtle notification
    toast.info('Connection restored', {
      description: 'Data has been refreshed',
      duration: 3000
    })
  }

  getIsConnected() {
    return this.isConnected
  }
}

// Export singleton instance
export const wsService = new WebSocketService()
