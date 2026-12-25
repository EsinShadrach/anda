package library

import (
	"context"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"anda/internal/httpx"
	"anda/internal/media"
	"anda/internal/store"
	"anda/internal/torrent"
)

const maxMagnetTrackers = 20

var (
	hexHashRE    = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	base32HashRE = regexp.MustCompile(`^[A-Za-z2-7]{32}$`)
	// "Dune 2021", "Dune (2021)"
	titleYearRE = regexp.MustCompile(`^(.*\S)\s+[(\[]?((?:19|20)\d{2})[)\]]?$`)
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

// findByName looks a film up in the catalog by the name someone gave it, with or without its
// year. Only the exact name counts (ignoring case and punctuation): no poster is better than
// the wrong film's. It returns an empty Meta when nothing matches or the catalog is down.
func (s *Service) findByName(ctx context.Context, title string) Meta {
	if s.Catalog == "" {
		return Meta{}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// The whole title first: "Blade Runner 2049" is a name, not a film from 2049.
	if m, ok := s.searchExact(ctx, title, ""); ok {
		return m
	}
	if p := titleYearRE.FindStringSubmatch(title); p != nil {
		if m, ok := s.searchExact(ctx, p[1], p[2]); ok {
			return m
		}
	}
	return Meta{}
}

func (s *Service) searchExact(ctx context.Context, name, year string) (Meta, bool) {
	want := plainName(name)
	if want == "" {
		return Meta{}, false
	}
	metas, err := s.addons.search(ctx, s.Catalog, name)
	if err != nil {
		s.Log.Warn("catalog search for a magnet", "err", err)
		return Meta{}, false
	}
	for _, m := range metas {
		if (m.Type == "" || m.Type == "movie") && validID(m.ID) && plainName(m.Name) == want && (year == "" || m.year() == year) {
			return m, true
		}
	}
	return Meta{}, false
}

// plainName is a film's name as compared: lower case, letters and digits only.
func plainName(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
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
	// The catalog gives the film its poster and year (for the room and its invite card).
	var m Meta
	catalogID := req.CatalogID
	switch {
	case catalogID != "":
		m, _ = s.meta(r.Context(), catalogID)
	case title != "":
		if m = s.findByName(r.Context(), title); m.ID != "" {
			catalogID, title = m.ID, m.Name
		}
	}
	if title == "" {
		title = "Magnet " + parsed.InfoHash[:8]
	}

	film, err := s.Media.PrepareTorrent(r.Context(), store.TorrentMedia{
		Title: title, CatalogID: catalogID, InfoHash: parsed.InfoHash, FileIdx: req.FileIdx,
		Poster: m.Poster, Year: m.year(),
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
