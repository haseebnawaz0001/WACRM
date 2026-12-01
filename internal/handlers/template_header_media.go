package handlers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shridarpatil/whatomate/internal/safehttp"
)

// headerMediaRule is what WhatsApp accepts for one template header type.
// Sizes follow Meta's media limits for Cloud API uploads.
type headerMediaRule struct {
	maxBytes int64
	types    []string
}

var headerMediaRules = map[string]headerMediaRule{
	"IMAGE": {5 << 20, []string{"image/jpeg", "image/png"}},
	"VIDEO": {16 << 20, []string{"video/mp4", "video/3gpp"}},
	"DOCUMENT": {100 << 20, []string{
		"application/pdf", "text/plain",
		"application/msword", "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.ms-excel", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.ms-powerpoint", "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	}},
}

// headerMediaFetchTimeout bounds the whole download, including a slow body.
const headerMediaFetchTimeout = 30 * time.Second

// fetchTemplateHeaderMedia downloads a template header file from a URL the
// caller supplied (SEC-05). It never reaches the private network, stops at
// WhatsApp's size limit for the header type, and accepts only the file types
// WhatsApp accepts. The returned error message is safe to show the user.
func (a *App) fetchTemplateHeaderMedia(headerType, rawURL string) ([]byte, string, error) {
	rule, ok := headerMediaRules[headerType]
	if !ok {
		return nil, "", errors.New("This template has no media header")
	}
	client := a.HTTPClient
	if client == nil {
		client = safehttp.NewClient(headerMediaFetchTimeout)
	}
	ctx, cancel := context.WithTimeout(context.Background(), headerMediaFetchTimeout)
	defer cancel()

	body, mediaType, err := safehttp.Fetch(ctx, client, rawURL, rule.maxBytes, rule.types)
	if err == nil {
		return body, mediaType, nil
	}
	var se *safehttp.StatusError
	switch {
	case errors.Is(err, safehttp.ErrTooLarge):
		return nil, "", fmt.Errorf("The header file is larger than WhatsApp allows (%d MB)", rule.maxBytes>>20)
	case errors.Is(err, safehttp.ErrContentType):
		return nil, "", fmt.Errorf("The header file type is not supported for a %s header", headerType)
	case errors.As(err, &se):
		return nil, "", fmt.Errorf("Header media URL returned status %d", se.Code)
	default:
		a.Log.Warn("Failed to download template header media", "error", err)
		return nil, "", errors.New("Failed to download header media from URL")
	}
}
