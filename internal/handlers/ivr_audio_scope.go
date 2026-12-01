package handlers

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/shridarpatil/whatomate/internal/models"
)

// IVR audio ownership (SEC-26).
//
// Every org's IVR prompts, hold music and ringback tones live in one shared
// audio directory, and ServeIVRAudio served any of them by name. New uploads
// now carry the owning org in the filename (ivr_<org>_<uuid>.ogg, alongside
// the existing org_<org>_<type>.ogg for hold music and ringback), and a file
// is only served to the org it names.
//
// The org goes in the name rather than a subdirectory because the filename is
// what IVR flows and org settings store, and the calling engine joins it onto
// AudioDir as-is. A flat, org-prefixed name needs no change to the engine, the
// stored flows, the route (whose {filename} segment cannot carry a slash) or
// the frontend, and it gives the same isolation.
//
// Files uploaded before this change (bare <uuid>.ogg) and TTS output
// (tts_<hash>.ogg, shared by content) carry no org. Those are served only when
// one of the caller's own IVR flows or org settings references the name, or it
// is the server's configured default hold music or ringback.

var orgAudioNameRe = regexp.MustCompile(`^(?:ivr|org)_([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})_`)

// newIVRAudioFilename names an uploaded IVR prompt for its organization.
func newIVRAudioFilename(orgID uuid.UUID) string {
	return fmt.Sprintf("ivr_%s_%s.ogg", orgID, uuid.New())
}

// audioFileOwner returns the org encoded in an audio filename, if any.
func audioFileOwner(filename string) (uuid.UUID, bool) {
	m := orgAudioNameRe.FindStringSubmatch(filename)
	if m == nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(m[1])
	if err != nil {
		return uuid.Nil, false
	}
	return id, true
}

// ivrAudioVisibleToOrg reports whether orgID may fetch the named audio file.
func (a *App) ivrAudioVisibleToOrg(orgID uuid.UUID, filename string) bool {
	if owner, ok := audioFileOwner(filename); ok {
		return owner == orgID
	}

	// Legacy and shared names: the server's own defaults are public to every
	// org, since every org hears them.
	if cfg := a.Config; cfg != nil {
		if filename == cfg.Calling.HoldMusicFile || (cfg.Calling.RingbackFile != "" && filename == cfg.Calling.RingbackFile) {
			return true
		}
	}

	// Otherwise the caller's org must reference the file itself.
	var flows int64
	a.DB.Model(&models.IVRFlow{}).
		Where("organization_id = ? AND menu::text LIKE ? ESCAPE '\\'", orgID, "%"+ivrAudioLikeEscape(`"`+filename+`"`)+"%").
		Count(&flows)
	if flows > 0 {
		return true
	}

	var org models.Organization
	if err := a.DB.Select("id, settings").Where("id = ?", orgID).First(&org).Error; err == nil && org.Settings != nil {
		for _, key := range []string{"hold_music_file", "ringback_file"} {
			if v, _ := org.Settings[key].(string); v == filename {
				return true
			}
		}
	}
	return false
}

// foreignAudioReference returns the first audio filename in an IVR flow that
// names a different org, so a flow cannot be made to play (or, through the
// reference fallback, serve) another org's audio.
func foreignAudioReference(orgID uuid.UUID, menu any) (string, bool) {
	switch v := menu.(type) {
	case string:
		if owner, ok := audioFileOwner(v); ok && owner != orgID {
			return v, true
		}
	case map[string]any:
		for _, child := range v {
			if name, ok := foreignAudioReference(orgID, child); ok {
				return name, true
			}
		}
	case models.JSONB:
		return foreignAudioReference(orgID, map[string]any(v))
	case []any:
		for _, child := range v {
			if name, ok := foreignAudioReference(orgID, child); ok {
				return name, true
			}
		}
	}
	return "", false
}

// ivrAudioLikeEscape escapes LIKE wildcards so a filename matches literally.
func ivrAudioLikeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// orgMayUseAudioFile reports whether an org may point its hold music or
// ringback setting at a file: empty (back to the default), a plain file name
// with no path, and one the org can already reach — its own org-prefixed
// upload, the server default, or a legacy file it already references.
func (a *App) orgMayUseAudioFile(orgID uuid.UUID, filename string) bool {
	if filename == "" {
		return true
	}
	if strings.ContainsAny(filename, "/\\") || strings.Contains(filename, "..") {
		return false
	}
	return a.ivrAudioVisibleToOrg(orgID, filename)
}
