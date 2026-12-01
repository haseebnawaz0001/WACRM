package handlers

import "github.com/shridarpatil/whatomate/internal/crmactions"

// AutomationMessengerForTest exposes the messenger automation rules send
// through, so a test can show its sends carry the rule's Origin.
func (a *App) AutomationMessengerForTest() crmactions.Messenger {
	return automationMessenger{app: a}
}
