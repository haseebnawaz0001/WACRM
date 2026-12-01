/** The contact info panel a chatbot flow configures for the inbox. */

export interface PanelField {
  key: string
  label: string
  order: number
  display_type?: 'text' | 'badge' | 'tag'
  color?: 'default' | 'success' | 'warning' | 'error' | 'info'
  /**
   * Copies the value onto a contact custom field as well as showing it
   * (plan 10, S7). Panel fields are session data by default; this marks the
   * ones that are facts about the customer rather than about one conversation.
   */
  save_to_field?: string
}

export interface PanelSection {
  id: string
  label: string
  columns: 1 | 2
  collapsible: boolean
  default_collapsed: boolean
  order: number
  fields: PanelField[]
}

export interface PanelConfig {
  sections: PanelSection[]
}
