/**
 * WhatsApp Business accounts and message templates, as the /accounts and
 * /templates endpoints return them. These used to be redeclared in each view
 * (review FED-09); views that only show a few fields still use this type.
 */

export interface WhatsAppAccount {
  id: string
  name: string
  app_id: string
  phone_id: string
  business_id: string
  webhook_verify_token: string
  api_version: string
  is_default_incoming: boolean
  is_default_outgoing: boolean
  auto_read_receipt: boolean
  business_calling_enabled: boolean
  status: string
  has_access_token: boolean
  has_app_secret: boolean
  /**
   * True when neither this account nor the server has an app secret, so the
   * server refuses this number's incoming webhooks.
   */
  inbound_blocked?: boolean
  phone_number?: string
  display_name?: string
  created_by_id?: string
  created_by_name?: string
  updated_by_id?: string
  updated_by_name?: string
  created_at: string
  updated_at: string
}

/** The two fields an account picker needs. */
export type WhatsAppAccountSummary = Pick<WhatsAppAccount, 'id' | 'name'>

export interface Template {
  id: string
  whatsapp_account: string
  meta_template_id: string
  name: string
  display_name: string
  language: string
  category: string
  status: string
  header_type: string
  header_content: string
  body_content: string
  footer_content: string
  buttons: any[]
  sample_values: any[]
  add_security_recommendation?: boolean
  code_expiration_minutes?: number
  created_by_name?: string
  updated_by_name?: string
  created_at: string
  updated_at: string
  quality_rating?: string
}
