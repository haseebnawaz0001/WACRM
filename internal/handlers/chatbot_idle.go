package handlers

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
	"gorm.io/gorm"
)

// The chatbot's idle handling (review DUP-11 / COR-21 / COR-22).
//
// Two jobs used to watch idle chatbot conversations: the session timeout and
// the SLA processor's client-inactivity pass. Both read chatbot_settings,
// which has one row per WhatsApp account plus an organization-wide default,
// and both got that wrong in opposite directions: the timeout filtered
// sessions by organization alone, so every account got whichever account's
// timeout came last (COR-21), and the SLA pass kept the first row per
// organization, so every other account's SLA settings were ignored (COR-22).
//
// RunChatbotIdle is now the one job. It resolves the settings into scopes —
// one per account row, and one for the default covering every account
// without a row of its own — and applies each scope's settings to that
// scope's sessions, transfers and contacts only.

// settingsScope is the set of conversations one chatbot_settings row governs.
type settingsScope struct {
	settings models.ChatbotSettings
	// account is the WhatsApp account the row belongs to; "" for the
	// organization default.
	account string
	// exclude lists, for the default, the accounts that have their own row.
	exclude []string
}

// apply narrows a query on a table with a WhatsApp account column to this
// scope.
func (sc settingsScope) apply(q *gorm.DB, column string) *gorm.DB {
	if sc.account != "" {
		return q.Where(column+" = ?", sc.account)
	}
	if len(sc.exclude) > 0 {
		return q.Where(column+" NOT IN ?", sc.exclude)
	}
	return q
}

// scopeOf is the scope of a single settings row taken on its own.
func scopeOf(s models.ChatbotSettings) settingsScope {
	return settingsScope{settings: s, account: s.WhatsAppAccount}
}

// settingsScopes resolves settings rows into scopes, the same way
// getChatbotSettingsCached resolves them for one message: an account's own row
// wins, and the organization default covers the rest.
func settingsScopes(rows []models.ChatbotSettings) []settingsScope {
	type orgRows struct {
		def      *models.ChatbotSettings
		accounts []models.ChatbotSettings
		seen     map[string]bool
	}
	byOrg := map[uuid.UUID]*orgRows{}
	var order []uuid.UUID
	for i := range rows {
		r := rows[i]
		o := byOrg[r.OrganizationID]
		if o == nil {
			o = &orgRows{seen: map[string]bool{}}
			byOrg[r.OrganizationID] = o
			order = append(order, r.OrganizationID)
		}
		if r.WhatsAppAccount == "" {
			if o.def == nil {
				o.def = &r
			}
			continue
		}
		if o.seen[r.WhatsAppAccount] {
			continue
		}
		o.seen[r.WhatsAppAccount] = true
		o.accounts = append(o.accounts, r)
	}

	var out []settingsScope
	for _, orgID := range order {
		o := byOrg[orgID]
		exclude := make([]string, 0, len(o.accounts))
		for _, r := range o.accounts {
			out = append(out, scopeOf(r))
			exclude = append(exclude, r.WhatsAppAccount)
		}
		if o.def != nil {
			out = append(out, settingsScope{settings: *o.def, exclude: exclude})
		}
	}
	return out
}

// chatbotSettingsScopes loads every settings row and resolves it into scopes.
func (a *App) chatbotSettingsScopes(ctx context.Context) ([]settingsScope, error) {
	var rows []models.ChatbotSettings
	if err := a.DB.WithContext(ctx).Order("created_at").Find(&rows).Error; err != nil {
		return nil, err
	}
	return settingsScopes(rows), nil
}

// RunChatbotIdle is the one idle job for chatbot conversations: sessions past
// their account's timeout end, then the SLA pass (transfer deadlines and
// client inactivity) runs per account. The scheduler runs it under its leader
// lock, so replicas do not each send the same warnings.
func (a *App) RunChatbotIdle(ctx context.Context) error {
	if err := a.TimeoutStaleChatSessions(ctx); err != nil {
		a.Log.Error("chatbot session timeouts failed", "error", err)
	}
	return NewSLAProcessor(a).RunOnce(ctx)
}

// Per-contact chatbot lock (COR-04).
const (
	chatbotLockPrefix = "chatbot:contact-lock:"
	// chatbotLockTTL outlives the longest a turn can take (an AI call and a
	// few API nodes), so a crashed holder frees the contact on its own.
	chatbotLockTTL = 2 * time.Minute
	// chatbotLockWait is how long a second inbound waits for the first.
	chatbotLockWait = 30 * time.Second
)

// releaseLockScript deletes the lock only if this holder still owns it, so a
// turn that outlived the TTL cannot release the next holder's lock.
const releaseLockScript = `if redis.call("get", KEYS[1]) == ARGV[1] then return redis.call("del", KEYS[1]) else return 0 end`

// lockChatbotContact makes inbounds for one contact take turns across every
// replica. It returns the release function. Without Redis, or when the wait
// runs out, it logs and lets the turn run: a customer's message must still be
// answered, and the unique session index and message-id index still keep the
// worst outcomes (two sessions, a doubly-recorded message) out.
func (a *App) lockChatbotContact(ctx context.Context, contactID uuid.UUID) func() {
	noop := func() {}
	if a.Redis == nil {
		return noop
	}
	key := chatbotLockPrefix + contactID.String()
	token := uuid.NewString()
	deadline := time.Now().Add(chatbotLockWait)
	for {
		ok, err := a.Redis.SetNX(ctx, key, token, chatbotLockTTL).Result()
		if err != nil {
			a.Log.Warn("chatbot contact lock unavailable; continuing without it", "contact_id", contactID, "error", err)
			return noop
		}
		if ok {
			return func() {
				_ = a.Redis.Eval(context.Background(), releaseLockScript, []string{key}, token).Err()
			}
		}
		if time.Now().After(deadline) {
			a.Log.Warn("timed out waiting for the chatbot contact lock; continuing", "contact_id", contactID)
			return noop
		}
		select {
		case <-ctx.Done():
			return noop
		case <-time.After(50 * time.Millisecond):
		}
	}
}
