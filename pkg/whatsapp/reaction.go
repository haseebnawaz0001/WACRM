package whatsapp

import (
	"context"
	"fmt"
	"net/http"
)

// SendReaction reacts to a message the recipient sent or received. An empty
// emoji removes the reaction.
//
// It goes through the same request path as every other send, so it addresses
// the recipient by BSUID as well as phone and reports Meta's error back to the
// caller instead of logging it from a goroutine (COR-34).
func (c *Client) SendReaction(ctx context.Context, account *Account, rcpt Recipient, messageID, emoji string) error {
	if messageID == "" {
		return fmt.Errorf("cannot react to a message that has no WhatsApp message id")
	}
	payload := map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"type":              "reaction",
		"reaction": map[string]any{
			"message_id": messageID,
			"emoji":      emoji,
		},
	}
	rcpt.SetOnPayload(payload)

	if _, err := c.doRequest(ctx, http.MethodPost, c.buildMessagesURL(account), payload, account.AccessToken); err != nil {
		return fmt.Errorf("failed to send reaction: %w", err)
	}
	return nil
}
