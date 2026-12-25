package library

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"anda/internal/protocol"
	"anda/internal/store"
)

type magnetPreparer struct {
	got     *store.TorrentMedia
	sources []string
}

func (f *magnetPreparer) PrepareTorrent(_ context.Context, t store.TorrentMedia, sources []string) (store.Media, error) {
	f.got = &t
	f.sources = sources
	return store.Media{ID: 42, Title: t.Title, HLSState: store.HLSRemuxing}, nil
}
func (f *magnetPreparer) Info(context.Context, int64) (protocol.Media, error) {
	return protocol.Media{}, nil
}

func TestParseMagnet(t *testing.T) {
	// User-style magnet link with newline in dn=.
	m, err := parseMagnet("magnet:?xt=urn:btih:22ED8D8D4AA56A1BBFF7E3B92F07A9234B4F1D9F&dn=Torrentio%0A4k%20HDR&tr=udp%3A%2F%2Ftracker.opentrackr.org%3A1337%2Fannounce&tr=ftp%3A%2F%2Fbad")
	if err != nil {
		t.Fatal(err)
	}
	if m.InfoHash != "22ed8d8d4aa56a1bbff7e3b92f07a9234b4f1d9f" {
		t.Fatalf("hash = %q", m.InfoHash)
	}
	if m.Title != "4k HDR" {
		t.Fatalf("title = %q, want %q", m.Title, "4k HDR")
	}
	if len(m.Trackers) != 1 || m.Trackers[0] != "tracker:udp://tracker.opentrackr.org:1337/announce" {
		t.Fatalf("trackers = %+v", m.Trackers)
	}

	// Bare 40-char hex hash.
	m, err = parseMagnet("22ed8d8d4aa56a1bbff7e3b92f07a9234b4f1d9f")
	if err != nil || m.InfoHash != "22ed8d8d4aa56a1bbff7e3b92f07a9234b4f1d9f" {
		t.Fatalf("bare hash: %+v %v", m, err)
	}

	// Base32 btih (20 zero bytes -> 32 'A's).
	m, err = parseMagnet("magnet:?xt=urn:btih:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	if err != nil || m.InfoHash != strings.Repeat("0", 40) {
		t.Fatalf("base32: %+v %v", m, err)
	}

	for _, bad := range []string{
		"",
		"http://localhost:11470/22ed8d8d4aa56a1bbff7e3b92f07a9234b4f1d9f/0?",
		"magnet:?xt=urn:btih:short",
		"magnet:?dn=NoHash",
		"not-a-magnet",
	} {
		if _, err := parseMagnet(bad); err == nil {
			t.Errorf("parseMagnet(%q) should fail", bad)
		}
	}
}

func TestHandleMagnetAndTranscodeInclude(t *testing.T) {
	addon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			w.Write([]byte(`{"name":"Fake"}`))
		case "/stream/movie/tt0000009.json":
			w.Write([]byte(`{"streams":[
				{"name":"Fake\n4k HDR","title":"Film.2160p.HDR.HEVC\n👤 15 💾 3.5 GB","infoHash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","fileIdx":0}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer addon.Close()

	prep := &magnetPreparer{}
	s := &Service{
		StreamAddons: []string{addon.URL},
		Media:        prep,
		Authenticate: func(*http.Request) (store.User, error) { return store.User{ID: 1}, nil },
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// POST /api/library/magnet
	body := `{"magnet":"magnet:?xt=urn:btih:22ed8d8d4aa56a1bbff7e3b92f07a9234b4f1d9f&dn=Torrentio%0A4k%20HDR","file_idx":1}`
	res, err := http.Post(srv.URL+"/api/library/magnet", "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		t.Fatalf("magnet status = %d", res.StatusCode)
	}
	if prep.got == nil || prep.got.InfoHash != "22ed8d8d4aa56a1bbff7e3b92f07a9234b4f1d9f" || prep.got.FileIdx != 1 || prep.got.Title != "4k HDR" {
		t.Fatalf("prepared magnet = %+v", prep.got)
	}

	// Default streams hide video-incompatible stream.
	var def struct {
		Streams []Stream
		Hidden  map[string]int
	}
	r1, _ := http.Get(srv.URL + "/api/library/tt0000009/streams")
	json.NewDecoder(r1.Body).Decode(&def)
	r1.Body.Close()
	if len(def.Streams) != 0 || def.Hidden["video"] != 1 {
		t.Fatalf("default streams: %+v hidden=%+v", def.Streams, def.Hidden)
	}

	// With ?include=video, stream is listed with NeedsTranscode=true and preparable with ?transcode=1.
	var inc struct {
		Streams []Stream
	}
	r2, _ := http.Get(srv.URL + "/api/library/tt0000009/streams?include=video")
	json.NewDecoder(r2.Body).Decode(&inc)
	r2.Body.Close()
	if len(inc.Streams) != 1 || !inc.Streams[0].NeedsTranscode {
		t.Fatalf("include=video streams: %+v", inc.Streams)
	}
	prep.got = nil
	r3, _ := http.Post(srv.URL+"/api/library/tt0000009/streams/"+inc.Streams[0].Key+"/prepare", "application/json", nil)
	r3.Body.Close()
	if r3.StatusCode != http.StatusNotFound {
		t.Fatalf("prepare without transcode=1 should be 404, got %d", r3.StatusCode)
	}
	r4, _ := http.Post(srv.URL+"/api/library/tt0000009/streams/"+inc.Streams[0].Key+"/prepare?transcode=1", "application/json", nil)
	r4.Body.Close()
	if r4.StatusCode != http.StatusAccepted || prep.got == nil {
		t.Fatalf("prepare with transcode=1: status=%d got=%+v", r4.StatusCode, prep.got)
	}
}

// A film added by magnet gets its poster and year from the catalog when its title names one.
func TestMagnetPoster(t *testing.T) {
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/catalog/movie/top/search=dune.json", "/catalog/movie/top/search=Dune.json":
			w.Write([]byte(`{"metas":[
				{"id":"tt1","type":"movie","name":"Dune: Part Two","releaseInfo":"2024","poster":"https://img/2024.jpg"},
				{"id":"tt2","type":"series","name":"Dune","releaseInfo":"2000","poster":"https://img/series.jpg"},
				{"id":"tt3","type":"movie","name":"Dune","releaseInfo":"2021","poster":"https://img/2021.jpg"},
				{"id":"tt4","type":"movie","name":"Dune","releaseInfo":"1984","poster":"https://img/1984.jpg"}]}`))
		case "/catalog/movie/top/search=Blade Runner 2049.json":
			w.Write([]byte(`{"metas":[{"id":"tt5","type":"movie","name":"Blade Runner 2049","releaseInfo":"2017","poster":"https://img/2049.jpg"}]}`))
		case "/catalog/movie/top/search=Down.json":
			http.Error(w, "down", http.StatusForbidden)
		default:
			w.Write([]byte(`{"metas":[{"id":"tt6","type":"movie","name":"Something Else","poster":"https://img/no.jpg"}]}`))
		}
	}))
	defer catalog.Close()

	prep := &magnetPreparer{}
	s := &Service{
		Catalog:      catalog.URL,
		Media:        prep,
		Authenticate: func(*http.Request) (store.User, error) { return store.User{ID: 1}, nil },
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	mux := http.NewServeMux()
	s.Register(mux)
	for _, c := range []struct{ typed, title, id, poster, year string }{
		{"dune", "Dune", "tt3", "https://img/2021.jpg", "2021"},
		{"Dune (1984)", "Dune", "tt4", "https://img/1984.jpg", "1984"},
		{"Dune 1999", "Dune 1999", "", "", ""}, // no such film: not the wrong poster
		{"Blade Runner 2049", "Blade Runner 2049", "tt5", "https://img/2049.jpg", "2017"},
		{"Home video", "Home video", "", "", ""},
		{"Down", "Down", "", "", ""}, // the catalog failing doesn't stop the film
	} {
		prep.got = nil
		body, _ := json.Marshal(map[string]any{"magnet": strings.Repeat("ab", 20), "title": c.typed})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/library/magnet", bytes.NewReader(body)))
		if w.Code != http.StatusAccepted || prep.got == nil {
			t.Fatalf("%q: status %d %s", c.typed, w.Code, w.Body)
		}
		if g := prep.got; g.Title != c.title || g.CatalogID != c.id || g.Poster != c.poster || g.Year != c.year {
			t.Errorf("%q: got %+v", c.typed, *g)
		}
	}
}
