/**
 * An SSO provider. The admin endpoint (/settings/sso) returns its full
 * configuration; the public login endpoint (/auth/sso/providers) returns only
 * `provider` and `name`, so everything else is optional.
 */
export interface SSOProvider {
  provider: string
  /** Display name, sent by the public login endpoint. */
  name?: string
  client_id?: string
  has_secret?: boolean
  is_enabled?: boolean
  allow_auto_create?: boolean
  default_role?: string
  allowed_domains?: string
  /** Microsoft only: the Entra ID tenant sign-in is limited to. */
  tenant_id?: string
  auth_url?: string
  token_url?: string
  user_info_url?: string
}
