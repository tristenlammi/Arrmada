package convert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"

	"github.com/tristenlammi/arrmada/internal/debrid/debridpath"
)

// errServed is a file served from TorBox (a library link into a debrid mount): Convert
// never reads one — not to convert it, not to probe it, not even to stat it — because a
// read through a stalled mount can hang for ever (the 2026-12-14 update that couldn't
// stop the container).
var errServed = errors.New("served from TorBox — Convert leaves it alone")

// probeCache persists ffprobe results so the library scan doesn't re-analyze
// every file on each restart. An entry is valid only while the file's size and
// mtime are unchanged AND it was written by the current probe schema; any change
// (or a missing file) forces a fresh probe.
// Backed by the convert_probe_cache table.
type probeCache struct{ db *sql.DB }

// probeSchemaVersion invalidates cached probes when MediaInfo gains fields the
// pipelines rely on. Bumped for DVProfile / Interlaced / VideoIndex / FrameRateRat —
// without this, a DV profile 5 file with a stale cache entry could still reach the
// encoder router looking like plain HDR.
const probeSchemaVersion = 4 // 3: track titles/commentary/forced, Dolby Vision base layer; 4: Atmos/lossless audio

// cachedProbe wraps MediaInfo with the schema version it was probed under.
type cachedProbe struct {
	Ver int `json:"ver"`
	MediaInfo
}

// get returns the cached MediaInfo for path when the stored size + mtime match
// the current file (i.e. the file hasn't changed since it was probed).
func (c *probeCache) get(ctx context.Context, path string, size, mtime int64) (*MediaInfo, bool) {
	var infoJSON string
	err := c.db.QueryRowContext(ctx,
		`SELECT info_json FROM convert_probe_cache WHERE path = ? AND size_bytes = ? AND mtime_unix = ?`,
		path, size, mtime).Scan(&infoJSON)
	if err != nil {
		return nil, false
	}
	var cp cachedProbe
	if json.Unmarshal([]byte(infoJSON), &cp) != nil || cp.Ver != probeSchemaVersion {
		return nil, false // unreadable or pre-schema-bump — re-probe
	}
	mi := cp.MediaInfo
	return &mi, true
}

// put upserts a probe result for path, stamped with the file's size + mtime.
func (c *probeCache) put(ctx context.Context, path string, size, mtime int64, mi *MediaInfo) {
	b, err := json.Marshal(cachedProbe{Ver: probeSchemaVersion, MediaInfo: *mi})
	if err != nil {
		return
	}
	_, _ = c.db.ExecContext(ctx,
		`INSERT INTO convert_probe_cache (path, size_bytes, mtime_unix, info_json, probed_at)
		 VALUES (?, ?, ?, ?, datetime('now'))
		 ON CONFLICT(path) DO UPDATE SET
		   size_bytes = excluded.size_bytes,
		   mtime_unix = excluded.mtime_unix,
		   info_json  = excluded.info_json,
		   probed_at  = excluded.probed_at`,
		path, size, mtime, string(b))
}

// probeCached returns a file's MediaInfo from the cache when the file is
// unchanged, otherwise runs ffprobe once and stores the result. This is what the
// read-only library scan uses so it only ever probes new or changed files.
func (s *Service) probeCached(ctx context.Context, path string) (*MediaInfo, error) {
	if debridpath.SkipRead(path) {
		return nil, errServed
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	size, mtime := fi.Size(), fi.ModTime().Unix()
	if s.cache != nil {
		if mi, ok := s.cache.get(ctx, path, size, mtime); ok {
			return mi, nil
		}
	}
	mi, err := probe(ctx, s.ffprobe, path)
	if err != nil {
		return nil, err
	}
	if s.cache != nil {
		s.cache.put(ctx, path, size, mtime, mi)
	}
	return mi, nil
}

// WarmCache probes any library file not already cached, off the request path, so
// the first Convert page load after a restart is instant instead of triggering a
// full ffprobe sweep. Safe to run in a background goroutine; respects ctx.
func (s *Service) WarmCache(ctx context.Context) {
	if s.cache == nil {
		return
	}
	warmed := 0
	warm := func(path string) {
		// A film or episode served from TorBox is never read: its stat and probe would go
		// through the rclone mount (this sweep once hung a whole update on one).
		if debridpath.SkipRead(path) {
			return
		}
		fi, err := os.Stat(path)
		if err != nil {
			return
		}
		if _, ok := s.cache.get(ctx, path, fi.Size(), fi.ModTime().Unix()); ok {
			return // already cached and unchanged
		}
		if mi, err := probe(ctx, s.ffprobe, path); err == nil {
			s.cache.put(ctx, path, fi.Size(), fi.ModTime().Unix(), mi)
			warmed++
		}
	}

	if list, err := s.movies.List(ctx); err == nil {
		for _, m := range list {
			if ctx.Err() != nil {
				return
			}
			if m.HasFile && m.MovieFilePath != "" {
				warm(m.MovieFilePath)
			}
		}
	}

	if s.series != nil {
		if list, err := s.series.List(ctx); err == nil {
			for _, sm := range list {
				if ctx.Err() != nil {
					return
				}
				full, err := s.series.Get(ctx, sm.ID)
				if err != nil {
					continue
				}
				for _, sn := range full.Seasons {
					for _, e := range sn.Episodes {
						if e.HasFile && e.FilePath != "" {
							warm(e.FilePath)
						}
					}
				}
			}
		}
	}

	if warmed > 0 {
		s.log.Info("convert: probe cache warmed", "files", warmed)
	}
}

// MediaInfoFor returns a file's media details, from the probe cache when the file is
// unchanged and by probing it once otherwise. Exported for the file-details view, which
// wants exactly what the Convert scan already computes — codec, resolution, HDR, bitrate
// and the audio/subtitle tracks.
func (s *Service) MediaInfoFor(ctx context.Context, path string) (*MediaInfo, error) {
	return s.probeCached(ctx, path)
}
