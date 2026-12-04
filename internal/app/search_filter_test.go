package app

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"mygo-music/internal/music"
)

// Selecting a source-advertised search filter reloads search results with that
// filter ID.
func TestSearchFilterSwitchesResults(t *testing.T) {
	a := newTestApp()
	ch := posts(a)
	fake(a).caps["searchFilters"] = true
	a.library.caps["searchFilters"] = true
	fake(a).searchFilters = func() ([]music.SearchFilter, error) {
		return []music.SearchFilter{
			{ID: "", Label: "All"},
			{ID: "ncm", Label: "NCM"},
			{ID: "bili", Label: "Bili"},
		}, nil
	}
	fake(a).search = func(query string, kind music.SearchKind, offset int) (*music.SearchResult, error) {
		return &music.SearchResult{Tracks: []music.Track{song("all:1", "All Track", "Artist")}}, nil
	}
	fake(a).searchFiltered = func(query string, kind music.SearchKind, offset int, filter string) (*music.SearchResult, error) {
		return &music.SearchResult{Tracks: []music.Track{song(filter+":1", "Filtered "+filter, "Artist")}}, nil
	}

	a.search("qwq")
	tt := ui.NewTester(a.view, 1200, 800)
	tt.Frame()
	until(t, ch, func() bool {
		return a.library.searchFiltersOnce && a.searches[a.route] != nil && a.searches[a.route].page.loaded
	})
	tt.Frame()

	if err := tt.Click("NCM"); err != nil {
		t.Fatalf("click NCM filter: %v", err)
	}
	until(t, ch, func() bool {
		d := a.searches[a.route]
		return a.route.filter == "ncm" && d != nil && d.page.loaded
	})
	if got := a.searches[a.route].res.Tracks; len(got) != 1 || got[0].ID != "ncm:1" {
		t.Fatalf("filtered tracks = %+v, want ncm:1", got)
	}
}
