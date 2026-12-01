package handlers

import "github.com/shridarpatil/whatomate/internal/models"

// CreateTransferToQueueForTest exposes the bot/keyword queue handoff, so a
// test can check a transfer the bot made is announced like one made by hand.
func (a *App) CreateTransferToQueueForTest(account *models.WhatsAppAccount, contact *models.Contact, source models.TransferSource) {
	a.createTransferToQueue(account, contact, source)
}
