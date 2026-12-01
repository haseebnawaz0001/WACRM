package safehttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

// validateFetchURL is ValidateURL; tests in this package swap it so Fetch can
// be exercised against a loopback test server.
var validateFetchURL = ValidateURL

// ErrTooLarge is returned by Fetch when the body is bigger than allowed.
var ErrTooLarge = errors.New("the file is larger than the allowed size")

// ErrContentType is returned by Fetch when the response is not one of the
// allowed media types.
var ErrContentType = errors.New("the file type is not allowed")

// StatusError is returned by Fetch when the server answers with anything but
// 200 OK.
type StatusError struct{ Code int }

func (e *StatusError) Error() string { return fmt.Sprintf("server returned status %d", e.Code) }

// Fetch downloads a user-supplied URL with a client built by NewClient. It
// validates the URL first, refuses a body over maxBytes without reading the
// rest of it, and refuses a Content-Type outside allowed (compared without
// parameters, case-insensitively). It returns the body and its media type.
//
// The client is a parameter so callers share one pooled client and tests can
// point it at a local server; production callers must pass a safe client.
func Fetch(ctx context.Context, client *http.Client, rawURL string, maxBytes int64, allowed []string) ([]byte, string, error) {
	if err := validateFetchURL(rawURL); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return nil, "", &StatusError{Code: resp.StatusCode}
	}
	if resp.ContentLength > maxBytes {
		return nil, "", ErrTooLarge
	}

	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, "", ErrContentType
	}
	mediaType = strings.ToLower(mediaType)
	ok := false
	for _, a := range allowed {
		if strings.EqualFold(a, mediaType) {
			ok = true
			break
		}
	}
	if !ok {
		return nil, mediaType, ErrContentType
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(body)) > maxBytes {
		return nil, "", ErrTooLarge
	}
	return body, mediaType, nil
}
