import { defineStore } from 'pinia'
import { ref, reactive, computed } from 'vue'
import { callLogsService, ivrFlowsService, callTransfersService, outgoingCallsService, type CallLog, type IVRFlow, type CallTransfer } from '@/services/api'
import { toast } from 'vue-sonner'
import { i18n } from '@/i18n'
import { unwrapResponse } from '@/lib/api-utils'

export const useCallingStore = defineStore('calling', () => {
  // Call Logs state
  const callLogs = ref<CallLog[]>([])
  const callLogsTotal = ref(0)
  const callLogsLoading = ref(false)
  const callLogsPage = ref(1)
  const callLogsLimit = ref(20)

  // IVR Flows state
  const ivrFlows = ref<IVRFlow[]>([])
  const ivrFlowsTotal = ref(0)
  const ivrFlowsLoading = ref(false)

  // Current items
  const currentCallLog = ref<CallLog | null>(null)
  const currentIVRFlow = ref<IVRFlow | null>(null)

  // Call Transfer state
  const waitingTransfers = ref<CallTransfer[]>([])
  const activeTransfer = ref<CallTransfer | null>(null)
  const localStream = ref<MediaStream | null>(null)
  const peerConnection = ref<RTCPeerConnection | null>(null)
  const isOnCall = ref(false)
  const callDuration = ref(0)
  const isMuted = ref(false)
  let durationTimer: number | null = null
  // Remote (caller/consumer) audio element. Held on a stable ref so the browser
  // doesn't garbage-collect it mid-call — otherwise the remote voice goes silent.
  let remoteAudioEl: HTMLAudioElement | null = null

  // Call permission state (in-memory only, cleared on refresh)
  const callPermissions = reactive(new Map<string, { status: string, expiresAt?: string }>())

  // Outgoing call state
  const outgoingCallLogId = ref<string | null>(null)
  const outgoingCallStatus = ref<'initiating' | 'ringing' | 'answered' | 'ended' | null>(null)
  const outgoingContactName = ref<string>('')
  const outgoingContactPhone = ref<string>('')
  const isOnHold = ref(false)
  const isTransferring = ref(false)

  // Computed
  const activeFlows = computed(() => ivrFlows.value.filter(f => f.is_active && f.is_call_start))
  const isOutgoingCall = computed(() => outgoingCallLogId.value !== null)

  // Call Logs actions
  async function fetchCallLogs(params?: {
    status?: string
    account?: string
    contact_id?: string
    direction?: string
    ivr_flow_id?: string
    phone?: string
    from?: string
    to?: string
    page?: number
    limit?: number
  }) {
    callLogsLoading.value = true
    try {
      const page = params?.page ?? callLogsPage.value
      const limit = params?.limit ?? callLogsLimit.value
      const response = await callLogsService.list({ ...params, page, limit })
      const data = unwrapResponse<{ call_logs?: CallLog[]; total?: number } | null>(response)
      callLogs.value = data?.call_logs ?? []
      callLogsTotal.value = data?.total ?? 0
      callLogsPage.value = page
    } catch {
      // Silently handle
    } finally {
      callLogsLoading.value = false
    }
  }

  async function fetchCallLog(id: string) {
    try {
      const response = await callLogsService.get(id)
      currentCallLog.value = unwrapResponse<CallLog>(response)
      return currentCallLog.value
    } catch {
      return null
    }
  }

  // IVR Flows actions
  async function fetchIVRFlows(params?: { search?: string; page?: number; limit?: number }) {
    ivrFlowsLoading.value = true
    try {
      const response = await ivrFlowsService.list(params)
      const data = unwrapResponse<{ ivr_flows?: IVRFlow[]; total?: number } | null>(response)
      ivrFlows.value = data?.ivr_flows ?? []
      ivrFlowsTotal.value = data?.total ?? 0
    } catch {
      // Silently handle
    } finally {
      ivrFlowsLoading.value = false
    }
  }

  async function fetchIVRFlow(id: string) {
    try {
      const response = await ivrFlowsService.get(id)
      currentIVRFlow.value = unwrapResponse<IVRFlow>(response)
      return currentIVRFlow.value
    } catch {
      return null
    }
  }

  async function createIVRFlow(flowData: Parameters<typeof ivrFlowsService.create>[0]) {
    const response = await ivrFlowsService.create(flowData)
    const flow = unwrapResponse<IVRFlow>(response)
    ivrFlows.value.unshift(flow)
    return flow
  }

  async function updateIVRFlow(id: string, flowData: Parameters<typeof ivrFlowsService.update>[1]) {
    const response = await ivrFlowsService.update(id, flowData)
    const updated = unwrapResponse<IVRFlow>(response)
    const idx = ivrFlows.value.findIndex(f => f.id === id)
    if (idx !== -1) {
      ivrFlows.value[idx] = updated
    }
    return updated
  }

  async function deleteIVRFlow(id: string) {
    await ivrFlowsService.delete(id)
    ivrFlows.value = ivrFlows.value.filter(f => f.id !== id)
  }

  // ICE server config (fetched from backend). Only successes are cached, and
  // only until the TURN credentials expire: caching a failure, or stale
  // time-limited credentials, would leave calls from behind NAT failing for
  // the rest of the session (review FE-16).
  let cachedICEServers: RTCIceServer[] | null = null
  let cachedICEServersUntil = 0

  async function getICEServers(): Promise<RTCIceServer[]> {
    if (cachedICEServers && Date.now() < cachedICEServersUntil) return cachedICEServers
    try {
      const response = await outgoingCallsService.getICEServers()
      const data = unwrapResponse<{ ice_servers?: RTCIceServer[] } | null>(response)
      const servers = data?.ice_servers ?? []
      const mapped: RTCIceServer[] = servers.map((s) => ({
        urls: s.urls,
        ...(s.username && { username: s.username, credential: s.credential }),
      }))
      cachedICEServers = mapped
      cachedICEServersUntil = iceServersExpiry(mapped)
      return mapped
    } catch {
      // Don't remember the failure: the next call tries again.
      return cachedICEServers && Date.now() < cachedICEServersUntil ? cachedICEServers : []
    }
  }

  function resetICEServers() {
    cachedICEServers = null
    cachedICEServersUntil = 0
  }

  // Call Transfer actions
  async function fetchWaitingTransfers() {
    try {
      const response = await callTransfersService.list({ status: 'waiting' })
      const data = unwrapResponse<{ call_transfers?: CallTransfer[] } | null>(response)
      waitingTransfers.value = data?.call_transfers ?? []
    } catch {
      // Silently handle
    }
  }

  async function acceptTransfer(id: string) {
    // Snapshot the transfer before the API call — the server broadcasts
    // call_transfer_connected immediately which removes it from waitingTransfers
    // via the WebSocket handler before this function completes.
    const transfer = waitingTransfers.value.find(t => t.id === id)
    waitingTransfers.value = waitingTransfers.value.filter(t => t.id !== id)

    // Get microphone access
    let stream: MediaStream
    try {
      stream = await navigator.mediaDevices.getUserMedia({ audio: true })
    } catch {
      throw new Error(i18n.global.t('callTransfers.microphoneRequired'))
    }

    localStream.value = stream

    // Create RTCPeerConnection with configured ICE servers
    const iceServers = await getICEServers()
    const pc = new RTCPeerConnection({ iceServers })
    peerConnection.value = pc

    // Add local audio track
    stream.getAudioTracks().forEach(track => {
      pc.addTrack(track, stream)
    })

    // Handle remote audio (caller's voice)
    pc.ontrack = (event) => {
      // A queued ontrack can still fire after cleanup() tore this call down
      // (or after a new call replaced the connection); recreating the audio
      // element here would leak it and play ghost audio from a dead stream.
      if (peerConnection.value !== pc) return
      if (!remoteAudioEl) remoteAudioEl = new Audio()
      remoteAudioEl.srcObject = event.streams[0]
      remoteAudioEl.play().catch(() => { /* ignore autoplay */ })
    }

    // Clean up when WebRTC connection drops
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === 'disconnected' || pc.connectionState === 'failed' || pc.connectionState === 'closed') {
        cleanup()
      }
    }

    // Create SDP offer
    const offer = await pc.createOffer()
    await pc.setLocalDescription(offer)

    // Wait for ICE gathering (with 3s timeout to avoid long TURN delays)
    await new Promise<void>((resolve) => {
      if (pc.iceGatheringState === 'complete') {
        resolve()
        return
      }
      const timeout = setTimeout(resolve, 3000)
      pc.onicegatheringstatechange = () => {
        if (pc.iceGatheringState === 'complete') {
          clearTimeout(timeout)
          resolve()
        }
      }
    })

    const sdpOffer = pc.localDescription?.sdp
    if (!sdpOffer) {
      cleanup()
      throw new Error('Failed to generate SDP offer')
    }

    // Send offer to server, get answer
    const response = await callTransfersService.connect(id, sdpOffer)
    const sdpAnswer = unwrapResponse<{ sdp_answer?: string } | null>(response)?.sdp_answer

    // Set remote description
    await pc.setRemoteDescription(new RTCSessionDescription({
      type: 'answer',
      sdp: sdpAnswer
    }))

    // Transfer is now connected — use the snapshot taken before the API call
    if (transfer) {
      activeTransfer.value = { ...transfer, status: 'connected' }
    }
    isOnCall.value = true
    callDuration.value = 0

    // Start duration timer
    durationTimer = window.setInterval(() => {
      callDuration.value++
    }, 1000)
  }

  // Outgoing call actions
  async function makeOutgoingCall(contactId: string, contactName: string, whatsappAccount: string) {
    // Get microphone access
    let stream: MediaStream
    try {
      stream = await navigator.mediaDevices.getUserMedia({ audio: true })
    } catch {
      throw new Error(i18n.global.t('outgoingCalls.microphoneRequired'))
    }

    localStream.value = stream

    // Create RTCPeerConnection with configured ICE servers
    const iceServers = await getICEServers()
    const pc = new RTCPeerConnection({ iceServers })
    peerConnection.value = pc

    // Add local audio track
    stream.getAudioTracks().forEach(track => {
      pc.addTrack(track, stream)
    })

    // Handle remote audio (consumer's voice)
    pc.ontrack = (event) => {
      // Same late-ontrack guard as in acceptTransfer: never re-create
      // the audio element for a connection that is no longer the active one.
      if (peerConnection.value !== pc) return
      if (!remoteAudioEl) remoteAudioEl = new Audio()
      remoteAudioEl.srcObject = event.streams[0]
      remoteAudioEl.play().catch(() => { /* ignore autoplay */ })
    }

    // Clean up when WebRTC connection drops
    pc.onconnectionstatechange = () => {
      if (pc.connectionState === 'disconnected' || pc.connectionState === 'failed' || pc.connectionState === 'closed') {
        cleanup()
      }
    }

    // Create SDP offer
    const offer = await pc.createOffer()
    await pc.setLocalDescription(offer)

    // Wait for ICE gathering (with 3s timeout to avoid long TURN delays)
    await new Promise<void>((resolve) => {
      if (pc.iceGatheringState === 'complete') {
        resolve()
        return
      }
      const timeout = setTimeout(resolve, 3000)
      pc.onicegatheringstatechange = () => {
        if (pc.iceGatheringState === 'complete') {
          clearTimeout(timeout)
          resolve()
        }
      }
    })

    const sdpOffer = pc.localDescription?.sdp
    if (!sdpOffer) {
      cleanup()
      throw new Error('Failed to generate SDP offer')
    }

    // Send to server
    const response = await outgoingCallsService.initiate({
      contact_id: contactId,
      whatsapp_account: whatsappAccount,
      sdp_offer: sdpOffer,
    })
    const data = unwrapResponse<{ call_log_id: string; sdp_answer?: string }>(response)
    const callLogId = data.call_log_id
    const sdpAnswer = data.sdp_answer

    // Set remote description
    await pc.setRemoteDescription(new RTCSessionDescription({
      type: 'answer',
      sdp: sdpAnswer,
    }))

    // Update state
    outgoingCallLogId.value = callLogId
    outgoingCallStatus.value = 'initiating'
    outgoingContactName.value = contactName
    outgoingContactPhone.value = ''
    isOnCall.value = true
    callDuration.value = 0

    // Start duration timer
    durationTimer = window.setInterval(() => {
      callDuration.value++
    }, 1000)
  }

  async function initiateTransfer(teamId: string, agentId?: string) {
    const callLogId = outgoingCallLogId.value ?? activeTransfer.value?.call_log_id
    if (!callLogId) throw new Error(i18n.global.t('callTransfers.noActiveCall'))
    isTransferring.value = true
    try {
      await callTransfersService.initiate({
        call_log_id: callLogId,
        team_id: teamId,
        ...(agentId ? { agent_id: agentId } : {}),
      })
      cleanup() // Agent is disconnected — tear down local WebRTC
    } finally {
      isTransferring.value = false
    }
  }

  async function endCall() {
    if (outgoingCallLogId.value) {
      // Outgoing call hangup
      try {
        await outgoingCallsService.hangup(outgoingCallLogId.value)
      } catch {
        // Best effort
      }
    } else if (activeTransfer.value) {
      // Transfer call hangup
      try {
        await callTransfersService.hangup(activeTransfer.value.id)
      } catch {
        // Best effort
      }
    }
    cleanup()
  }

  function toggleMute() {
    if (localStream.value) {
      const audioTrack = localStream.value.getAudioTracks()[0]
      if (audioTrack) {
        audioTrack.enabled = !audioTrack.enabled
        isMuted.value = !audioTrack.enabled
      }
    }
  }

  async function holdCall() {
    const callLogId = outgoingCallLogId.value ?? activeTransfer.value?.call_log_id
    if (!callLogId) return
    await callLogsService.hold(callLogId)
    isOnHold.value = true
  }

  async function resumeCall() {
    const callLogId = outgoingCallLogId.value ?? activeTransfer.value?.call_log_id
    if (!callLogId) return
    await callLogsService.resume(callLogId)
    isOnHold.value = false
  }

  function cleanup() {
    if (durationTimer) {
      clearInterval(durationTimer)
      durationTimer = null
    }
    if (peerConnection.value) {
      peerConnection.value.close()
      peerConnection.value = null
    }
    if (localStream.value) {
      localStream.value.getTracks().forEach(t => t.stop())
      localStream.value = null
    }
    if (remoteAudioEl) {
      remoteAudioEl.pause()
      remoteAudioEl.srcObject = null
      remoteAudioEl = null
    }
    isOnCall.value = false
    isOnHold.value = false
    activeTransfer.value = null
    outgoingCallLogId.value = null
    outgoingCallStatus.value = null
    outgoingContactName.value = ''
    outgoingContactPhone.value = ''
    callDuration.value = 0
    isMuted.value = false
  }

  /** Ends any call and forgets session data; run on logout. */
  function teardown() {
    cleanup()
    resetICEServers()
    callPermissions.clear()
  }

  // Call permission helpers
  function getCallPermission(contactId: string) {
    return callPermissions.get(contactId) ?? null
  }

  function setCallPermissionPending(contactId: string) {
    callPermissions.set(contactId, { status: 'pending' })
  }

  // WebSocket handler for call events
  function handleCallEvent(type: string, payload: any) {
    switch (type) {
      case 'call_transfer_waiting':
        // Deduplicate: only add if this transfer ID isn't already in the list
        if (!waitingTransfers.value.some(t => t.id === payload.id)) {
          waitingTransfers.value.push(payload as CallTransfer)
        }
        break
      case 'call_transfer_connected':
        // Another agent accepted this transfer — remove from our waiting list
        waitingTransfers.value = waitingTransfers.value.filter(t => t.id !== payload.id)
        break
      case 'call_transfer_completed':
      case 'call_transfer_abandoned':
      case 'call_transfer_no_answer':
        waitingTransfers.value = waitingTransfers.value.filter(t => t.id !== payload.id)
        if (activeTransfer.value?.id === payload.id) {
          cleanup()
        }
        break
      case 'call_hold':
        if (isOnCall.value) {
          isOnHold.value = true
        }
        break
      case 'call_resumed':
        if (isOnCall.value) {
          isOnHold.value = false
        }
        break
      case 'call_ended':
        // If the agent is on a call that just ended, clean up
        if (isOnCall.value) {
          cleanup()
        }
        fetchCallLogs()
        break
      // Outgoing call events
      case 'outgoing_call_ringing':
        outgoingCallStatus.value = 'ringing'
        break
      case 'outgoing_call_answered':
        outgoingCallStatus.value = 'answered'
        break
      case 'outgoing_call_rejected':
        cleanup()
        break
      case 'outgoing_call_ended':
        cleanup()
        break
      case 'call_permission_update': {
        const t = i18n.global.t
        const contactId = payload.contact_id
        callPermissions.set(contactId, {
          status: payload.status,
          expiresAt: payload.expires_at,
        })
        if (payload.status === 'accepted') {
          toast.success(t('outgoingCalls.permissionAccepted'), {
            description: payload.contact_name || payload.contact_phone,
          })
        } else {
          toast.error(t('outgoingCalls.permissionDeclined'), {
            description: payload.contact_name || payload.contact_phone,
          })
        }
        break
      }
      default:
        // For regular call events, refresh call logs
        fetchCallLogs()
        break
    }
  }

  return {
    // Call logs
    callLogs,
    callLogsTotal,
    callLogsLoading,
    callLogsPage,
    callLogsLimit,
    currentCallLog,
    fetchCallLogs,
    fetchCallLog,
    // IVR flows
    ivrFlows,
    ivrFlowsTotal,
    ivrFlowsLoading,
    currentIVRFlow,
    activeFlows,
    fetchIVRFlows,
    fetchIVRFlow,
    createIVRFlow,
    updateIVRFlow,
    deleteIVRFlow,
    // Call transfers
    waitingTransfers,
    activeTransfer,
    isOnCall,
    callDuration,
    isMuted,
    isOnHold,
    fetchWaitingTransfers,
    acceptTransfer,
    endCall,
    toggleMute,
    holdCall,
    resumeCall,
    cleanup,
    teardown,
    isTransferring,
    initiateTransfer,
    // Outgoing calls
    outgoingCallLogId,
    outgoingCallStatus,
    outgoingContactName,
    outgoingContactPhone,
    isOutgoingCall,
    makeOutgoingCall,
    // Call permissions
    callPermissions,
    getCallPermission,
    setCallPermissionPending,
    // WS handler
    handleCallEvent
  }
})

const ICE_CACHE_DEFAULT_MS = 10 * 60 * 1000
const ICE_CACHE_MARGIN_MS = 60 * 1000

/**
 * When cached ICE servers stop being usable. Time-limited TURN credentials
 * (the TURN REST convention) carry their expiry as a Unix timestamp before the
 * first ':' of the username; anything else is re-fetched after ten minutes.
 */
export function iceServersExpiry(servers: RTCIceServer[], now = Date.now()): number {
  let until = now + ICE_CACHE_DEFAULT_MS
  for (const server of servers) {
    const match = /^(\d{9,}):/.exec(server.username ?? '')
    if (match) {
      until = Math.min(until, Number(match[1]) * 1000 - ICE_CACHE_MARGIN_MS)
    }
  }
  return until
}
