export type CampaignStatus =
  | 'draft'
  | 'scheduled'
  | 'running'
  | 'paused'
  | 'completed'
  | 'failed'
  | 'queued'
  | 'processing'
  | 'cancelled'

export interface Campaign {
  id: string
  name: string
  /** Set when the campaign is aimed at a saved segment (plan 05). */
  audience_type?: string
  segment_id?: string | null
  whatsapp_account?: string
  template_id?: string
  template_name?: string
  header_media_id?: string
  header_media_filename?: string
  header_media_mime_type?: string
  status: CampaignStatus
  total_recipients: number
  sent_count: number
  delivered_count: number
  read_count: number
  failed_count: number
  scheduled_at?: string
  started_at?: string
  completed_at?: string
  created_by_name?: string
  updated_by_name?: string
  created_at: string
  updated_at?: string
}
