package library

import (
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"anda/internal/httpx"
	"anda/internal/media"
	"anda/internal/store"
	"anda/internal/torrent"
)

const maxMagnetTrackers = 20

var (
	hexHashRE    = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	base32HashRE = regexp.MustCompile(`^[A-Za-z2-7]{32}$`)
)

// ParsedMagnet is the validated content of a magnet link or raw info hash.
type ParsedMagnet struct {
	InfoHash string
	Title    string
	Trackers []string // formatted as "tracker:<url>" for Stremio's streaming server
}

var errBadMagnet = errors.New("Enter a valid magnet link or 40-character info hash.")

// parseMagnet accepts either a magnet:?xt=urn:btih:... URI (40-char hex or 32-char base32)
// or a bare 40-char hex info hash.
func parseMagnet(raw string) (ParsedMagnet, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ParsedMagnet{}, errBadMagnet
	}
	if hexHashRE.MatchString(s) {
		return ParsedMagnet{InfoHash: strings.ToLower(s)}, nil
	}
	if !strings.HasPrefix(strings.ToLower(s), "magnet:") {
		return ParsedMagnet{}, errBadMagnet
	}
	u, err := url.Parse(s)
	if err != nil {
		return ParsedMagnet{}, errBadMagnet
	}
	q := u.Query()

	var hash string
	for _, xt := range q["xt"] {
		if h, ok := cutPrefixFold(xt, "urn:btih:"); ok {
			h = strings.TrimSpace(h)
			switch {
			case hexHashRE.MatchString(h):
				hash = strings.ToLower(h)
			case base32HashRE.MatchString(h):
				if dec, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(h)); err == nil && len(dec) == 20 {
					hash = hex.EncodeToString(dec)
				}
			}
			if hash != "" {
				break
			}
		}
	}
	if !torrent.ValidInfoHash(hash) {
		return ParsedMagnet{}, errBadMagnet
	}

	title := cleanDisplayName(q.Get("dn"))

	var trackers []string
	seen := map[string]bool{}
	for _, tr := range q["tr"] {
		tr = strings.TrimSpace(tr)
		if !validTracker(tr) || seen[tr] {
			continue
		}
		seen[tr] = true
		trackers = append(trackers, "tracker:"+tr)
		if len(trackers) >= maxMagnetTrackers {
			break
		}
	}
	return ParsedMagnet{InfoHash: hash, Title: title, Trackers: trackers}, nil
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

func validTracker(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "udp", "http", "https", "ws", "wss":
		return true
	}
	return false
}

// cleanDisplayName turns a magnet dn= value (e.g. "Torrentio\n4k HDR") into a single tidy line.
func cleanDisplayName(dn string) string {
	var parts []string
	for _, line := range strings.Split(dn, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			parts = append(parts, line)
		}
	}
	if len(parts) > 1 && strings.EqualFold(parts[0], "torrentio") {
		parts = parts[1:]
	}
	out := strings.Join(parts, " · ")
	if r := []rune(out); len(r) > 120 {
		out = string(r[:120])
	}
	return out
}

type magnetRequest struct {
	Magnet    string `json:"magnet"`
	Title     string `json:"title"`
	FileIdx   int    `json:"file_idx"`
	CatalogID string `json:"catalog_id"`
}

func (s *Service) handleMagnet(w http.ResponseWriter, r *http.Request) {
	if !s.authed(w, r) {
		return
	}
	var req magnetRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_request", "Couldn't read that request.")
		return
	}
	parsed, err := parseMagnet(req.Magnet)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "bad_magnet", err.Error())
		return
	}
	if req.FileIdx < 0 || req.FileIdx > 10000 {
		httpx.Error(w, http.StatusBadRequest, "bad_file_idx", "File index must be 0 or higher.")
		return
	}
	if req.CatalogID != "" && !validID(req.CatalogID) {
		httpx.Error(w, http.StatusBadRequest, "bad_catalog_id", "Invalid catalog ID.")
		return
	}
	title := strings.TrimSpace(req.Title)
	if r := []rune(title); len(r) > 120 {
		title = string(r[:120])
	}
	if title == "" {
		title = parsed.Title
	}
	if title == "" {
		title = "Magnet " + parsed.InfoHash[:8]
	}

	var poster, year string
	if req.CatalogID != "" {
		if m, err := s.meta(r.Context(), req.CatalogID); err == nil {
			poster, year = m.Poster, m.year()
		}
	}

	film, err := s.Media.PrepareTorrent(r.Context(), store.TorrentMedia{
		Title: title, CatalogID: req.CatalogID, InfoHash: parsed.InfoHash, FileIdx: req.FileIdx,
		Poster: poster, Year: year,
	}, parsed.Trackers)
	if errors.Is(err, media.ErrIncompatible) {
		httpx.Error(w, http.StatusUnprocessableEntity, "incompatible", "No playable video stream was found in that release.")
		return
	}
	if err != nil {
		if strings.Contains(err.Error(), "no torrent engine") {
			httpx.Error(w, http.StatusServiceUnavailable, "no_torrent_engine", "The torrent engine isn't configured on this server.")
			return
		}
		s.Log.Error("prepare magnet", "hash", parsed.InfoHash, "err", err)
		httpx.Error(w, http.StatusInternalServerError, "internal", "Couldn't start that magnet link.")
		return
	}
	httpx.JSON(w, http.StatusAccepted, map[string]any{"film": map[string]any{
		"id": film.ID, "title": film.Title, "state": stateOf(film),
	}})
}
