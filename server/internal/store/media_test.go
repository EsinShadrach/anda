package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Adding a film again fills in the poster it was saved without, and never replaces one.
func TestUpsertTorrentMediaDetails(t *testing.T) {
	ctx := context.Background()
	db, err := OpenSQLite(ctx, filepath.Join(t.TempDir(), "anda.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hash := strings.Repeat("ab", 20)
	var id int64
	for _, step := range []struct {
		add                   TorrentMedia
		title, catalog, image string
	}{
		{TorrentMedia{Title: "4k HDR"}, "4k HDR", "", ""},
		{TorrentMedia{Title: "Other name"}, "4k HDR", "", ""},
		{TorrentMedia{Title: "Dune", CatalogID: "tt3", Poster: "https://img/a.jpg", Year: "2021"}, "Dune", "tt3", "https://img/a.jpg"},
		{TorrentMedia{Title: "Wrong", CatalogID: "tt9", Poster: "https://img/b.jpg", Year: "1984"}, "Dune", "tt3", "https://img/a.jpg"},
		{TorrentMedia{Title: "4k HDR"}, "Dune", "tt3", "https://img/a.jpg"},
	} {
		step.add.InfoHash = hash
		m, err := db.UpsertTorrentMedia(ctx, step.add)
		if err != nil {
			t.Fatal(err)
		}
		if id == 0 {
			id = m.ID
		}
		if m.ID != id || m.Title != step.title || m.CatalogID != step.catalog || m.Poster != step.image {
			t.Errorf("after adding %+v: got %+v", step.add, m)
		}
	}
}
