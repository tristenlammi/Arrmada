package insights

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/tristenlammi/arrmada/internal/mediaserver"
	"github.com/tristenlammi/arrmada/internal/silo"
)

// Watching Silo. Silo's Jellyfin-compatible /Sessions lists only the plays of the token that
// asks, so a Silo connection is watched through Silo's own API instead: GET
// /api/v2/admin/sessions, every account's live plays, at the Silo address saved on the
// connection card. Each play is recorded like a Jellyfin one (server = 'jellyfin', the slot
// Silo uses), under the ids the rest of the slot uses: the title's Jellyfin-compatible id
// (packed from Silo's content id) and the viewer's Jellyfin-compatible user id (derived from
// account and profile), so plays, posters, Watch links and linked accounts all agree.
// Without a Silo address nothing is recorded (the poller sees no sessions and says why in
// the log once).

// siloKeyPrefix marks a recorded rating key made from a Silo content id that has no
// Jellyfin-compatible id: never a Plex rating key, never a poster.
const siloKeyPrefix = "silo-"

// siloSessions lists what is playing on Silo as neutral sessions.
func (j *jellyfinSource) siloSessions(ctx context.Context) ([]mediaserver.Session, error) {
	c := j.jf.SiloClient(ctx)
	if c == nil {
		if j.warnedNoSilo.CompareAndSwap(false, true) {
			j.s.log.Warn("insights: Silo watch monitoring needs Silo's own address on its connection card; nothing is recorded until then")
		}
		return nil, nil
	}
	j.warnedNoSilo.Store(false)
	raw, err := c.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mediaserver.Session, 0, len(raw))
	for _, ss := range raw {
		sess, ok := siloSession(ss)
		if !ok {
			continue
		}
		switch {
		case strings.EqualFold(ss.StreamLocation, "local"):
			sess.Local, sess.Location = true, "lan"
		case strings.EqualFold(ss.StreamLocation, "remote"):
			sess.Location = "wan"
		case j.s.geo.Lookup(sess.Address).Local:
			sess.Local, sess.Location = true, "lan"
		default:
			sess.Location = "wan"
		}
		out = append(out, sess)
	}
	return out, nil
}

// siloSession maps one of Silo's live plays onto the neutral session (pure, for tests).
// Only movies and episodes are recorded; audiobooks are Arrmada's audiobook server's to
// report, as on Jellyfin.
func siloSession(ss silo.Session) (mediaserver.Session, bool) {
	mt := strings.ToLower(strings.TrimSpace(ss.MediaType))
	if ss.SessionID == "" || ss.MediaItemID == "" || (mt != "movie" && mt != "episode") {
		return mediaserver.Session{}, false
	}
	state := "playing"
	if ss.IsPaused {
		state = "paused"
	}
	out := mediaserver.Session{
		Server: mediaserver.Jellyfin, SessionKey: JellyfinSessionKey("silo-" + ss.SessionID), Type: mt,
		Title: ss.MediaTitle, State: state,
		OffsetMS: int64(math.Round(ss.PositionSeconds * 1000)),
		UserID:   silo.PseudoUserID(ss.UserID, ss.ProfileID), UserName: siloViewerName(ss.Username, ss.ProfileName),
		Address: clientIP(ss.ClientIP), Product: ss.ClientName,
		SrcContainer: ss.SourceContainer, SrcVideoCodec: ss.SourceVideoCodec, SrcAudioCodec: ss.SourceAudioCodec,
		SrcResolution: streamRes(ss.SourceVideoHeight),
	}
	out.RatingKey, out.Thumb = siloItem(ss.MediaItemID)
	if ss.FileDuration != nil && *ss.FileDuration > 0 {
		out.DurationMS = int64(math.Round(*ss.FileDuration * 1000))
	}
	out.Device = firstNonEmpty(ss.ClientLabel, ss.ClientName)
	out.PlayerName = out.Device
	out.Platform = firstNonEmpty(ss.DevicePlatform, jellyfinPlatform(ss.ClientName))
	if mt == "episode" {
		out.ShowTitle, out.SeasonNum, out.Index = ss.SeriesTitle, ss.SeasonNumber, ss.EpisodeNum
		if ss.SeasonNumber > 0 {
			out.SeasonName = "Season " + strconv.Itoa(ss.SeasonNumber)
		}
		if show, ok := silo.SeriesContentID(ss.MediaItemID); ok {
			out.ShowRatingKey, out.ShowThumb = siloItem(show)
		}
	}
	if ss.SourceBitrateKbps != nil {
		out.SrcBitrate = *ss.SourceBitrateKbps
	}
	out.Bandwidth = out.SrcBitrate
	switch strings.ToLower(firstNonEmpty(ss.EffectiveMethod, ss.PlayMethod)) {
	case "transcode":
		out.Transcoding, out.VideoDecision, out.AudioDecision = true, "transcode", "copy"
		if ss.TranscodeAudio {
			out.AudioDecision = "transcode"
		}
	case "direct_stream": // the video copied, the audio converted
		out.Transcoding, out.VideoDecision, out.AudioDecision = true, "copy", "transcode"
	case "remux": // both copied into another container
		out.Transcoding, out.VideoDecision, out.AudioDecision = true, "copy", "copy"
	}
	if out.Transcoding {
		out.StreamVideoCodec, out.StreamAudioCodec, out.TranscodeCont = ss.TargetVideoCodec, ss.TargetAudioCodec, ss.OutputContainer
		if hw := strings.ToLower(strings.TrimSpace(ss.TranscodeHWAccel)); hw != "" && hw != "none" && hw != "software" && out.VideoDecision == "transcode" {
			out.TranscodeHW, out.HWTitle = true, hw
		}
		if ss.StreamBitrateKbps != nil && *ss.StreamBitrateKbps > 0 {
			out.Bandwidth = *ss.StreamBitrateKbps
		}
	}
	return out, true
}

// siloItem is the rating key and poster path a Silo content id is recorded under: its
// Jellyfin-compatible id (the same the library index and Recently added carry), or, for one
// that doesn't translate, "silo-<content id>" and no poster.
func siloItem(contentID string) (key, thumb string) {
	if id, ok := silo.CompatID(contentID); ok {
		id = silo.Compact(id)
		return id, JellyfinItemImage(id)
	}
	return siloKeyPrefix + contentID, ""
}

// siloViewerName is the person: the account's name, with the profile when it's another one
// ("alice (Kids)").
func siloViewerName(account, profile string) string {
	account, profile = strings.TrimSpace(account), strings.TrimSpace(profile)
	if profile == "" || strings.EqualFold(profile, account) {
		return account
	}
	if account == "" {
		return profile
	}
	return account + " (" + profile + ")"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// syncSiloUsers lists every profile of every Silo account (Silo's own API) as Insights
// people, so the People tab knows everyone who can watch, not only who has streamed.
func (j *jellyfinSource) syncSiloUsers(ctx context.Context) {
	c := j.jf.SiloClient(ctx)
	if c == nil {
		return
	}
	accounts, err := c.Accounts(ctx)
	if err != nil {
		j.s.log.Debug("insights: couldn't list Silo's accounts", "err", err)
		return
	}
	for _, a := range accounts {
		if !a.Enabled {
			continue
		}
		profiles, err := c.Profiles(ctx, a.ID)
		if err != nil {
			j.s.log.Debug("insights: couldn't list a Silo account's profiles", "err", err)
			continue
		}
		for _, p := range profiles {
			id := silo.PseudoUserID(a.ID, p.ID)
			if err := j.s.repo.upsertUser(ctx, mediaserver.Jellyfin, id, siloViewerName(a.Username, p.Name), "", 0); err != nil {
				j.s.log.Debug("insights: couldn't save a Silo user", "err", err)
			}
		}
	}
}
