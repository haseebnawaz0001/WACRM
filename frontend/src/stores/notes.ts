import { defineStore } from 'pinia'
import { ref } from 'vue'
import { notesService, type ConversationNote } from '@/services/api'
import { unwrapResponse } from '@/lib/api-utils'

export const useNotesStore = defineStore('notes', () => {
  const notes = ref<ConversationNote[]>([])
  const isLoading = ref(false)
  const isLoadingOlder = ref(false)
  const hasMore = ref(false)
  const currentContactId = ref<string | null>(null)

  // Helper: append a note only if it doesn't already exist
  function pushIfNew(note: ConversationNote) {
    if (!notes.value.some(n => n.id === note.id)) {
      notes.value.push(note)
    }
  }

  async function fetchNotes(contactId: string) {
    isLoading.value = true
    currentContactId.value = contactId
    try {
      const response = await notesService.list(contactId, { limit: 30 })
      const data = unwrapResponse<{ notes?: ConversationNote[]; has_more?: boolean }>(response)
      notes.value = data.notes || []
      hasMore.value = data.has_more ?? false
    } catch {
      notes.value = []
      hasMore.value = false
    } finally {
      isLoading.value = false
    }
  }

  async function fetchOlderNotes(contactId: string) {
    if (isLoadingOlder.value || !hasMore.value || notes.value.length === 0) return
    isLoadingOlder.value = true
    try {
      const oldestNote = notes.value[0]
      const response = await notesService.list(contactId, { limit: 30, before: oldestNote.id })
      const data = unwrapResponse<{ notes?: ConversationNote[]; has_more?: boolean }>(response)
      const olderNotes: ConversationNote[] = data.notes || []
      if (olderNotes.length > 0) {
        notes.value = [...olderNotes, ...notes.value]
      }
      hasMore.value = data.has_more ?? false
    } catch {
      // ignore
    } finally {
      isLoadingOlder.value = false
    }
  }

  async function createNote(contactId: string, content: string) {
    const response = await notesService.create(contactId, { content })
    const note = unwrapResponse<ConversationNote>(response)
    pushIfNew(note)
    return note
  }

  async function updateNote(contactId: string, noteId: string, content: string) {
    const response = await notesService.update(contactId, noteId, { content })
    const updated = unwrapResponse<ConversationNote>(response)
    const index = notes.value.findIndex(n => n.id === noteId)
    if (index !== -1) {
      notes.value[index] = updated
    }
    return updated
  }

  async function deleteNote(contactId: string, noteId: string) {
    await notesService.delete(contactId, noteId)
    notes.value = notes.value.filter(n => n.id !== noteId)
  }

  // WebSocket event handlers
  //
  // This store holds one contact's notes at a time, but note events reach every
  // client that has no contact selected — so a note a colleague wrote on another
  // customer was appended to whatever panel happened to be open (plan 10, S10).
  // Notes are internal and often blunt; showing one under the wrong customer is
  // worse than not showing it live at all.
  function belongsToCurrentContact(note: ConversationNote): boolean {
    return !note.contact_id || note.contact_id === currentContactId.value
  }

  function addNote(note: ConversationNote) {
    if (!belongsToCurrentContact(note)) return
    pushIfNew(note)
  }

  function onNoteUpdated(note: ConversationNote) {
    if (!belongsToCurrentContact(note)) return
    const index = notes.value.findIndex(n => n.id === note.id)
    if (index !== -1) {
      notes.value[index] = note
    }
  }

  function onNoteDeleted(noteId: string) {
    notes.value = notes.value.filter(n => n.id !== noteId)
  }

  function clearNotes() {
    notes.value = []
    hasMore.value = false
    currentContactId.value = null
  }

  return {
    notes,
    isLoading,
    isLoadingOlder,
    hasMore,
    currentContactId,
    fetchNotes,
    fetchOlderNotes,
    createNote,
    updateNote,
    deleteNote,
    addNote,
    onNoteUpdated,
    onNoteDeleted,
    clearNotes
  }
})
