package main

import (
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestParseTitlesCSV(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		csv     string
		want    []LibraryItem
		wantErr bool
	}{
		{
			name: "all columns, extras ignored, byte order mark",
			csv:  "\ufeffTitle,Year,Type,IMDB_ID,Price\nAlien,1979,movie,tt0078748,5\nSeverance,,TV,,\n",
			want: []LibraryItem{
				{MediaType: mediaMovie, Title: "Alien", Year: "1979", IMDbID: "tt0078748"},
				{MediaType: mediaSeries, Title: "Severance"},
			},
		},
		{
			name: "blank titles skipped and short rows allowed",
			csv:  "title,year\n,1999\nHeat\n",
			want: []LibraryItem{{MediaType: mediaMovie, Title: "Heat"}},
		},
		{name: "empty file", csv: "", wantErr: true},
		{name: "no title column", csv: "name\nAlien\n", wantErr: true},
		{name: "unknown type", csv: "title,type\nAlien,album\n", wantErr: true},
		{name: "title too long", csv: "title\n" + strings.Repeat("a", maxFilmTitleLen+1) + "\n", wantErr: true},
		{name: "too many rows", csv: "title\n" + strings.Repeat("a\n", maxCSVRows+1), wantErr: true},
		{name: "bad quoting", csv: "title\n\"Alien\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseTitlesCSV(strings.NewReader(tt.csv))
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseTitlesCSV() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseTitlesCSV() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestFilterByLibrary(t *testing.T) {
	t.Parallel()
	inLibraries := map[int][]string{1: {"Plex"}, 2: {"iTunes"}}
	tests := []struct {
		name, missing, missingName string
		want                       []int
	}{
		{name: "everything", want: []int{1, 2, 3}},
		{name: "in no library", missing: missingAny, want: []int{3}},
		{name: "not in one library", missing: "7", missingName: "Plex", want: []int{2, 3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got []int
			for _, item := range filterByLibrary([]ListItem{{ID: 1}, {ID: 2}, {ID: 3}}, inLibraries, tt.missing, tt.missingName) {
				got = append(got, item.ID)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("filterByLibrary() kept %v, want %v", got, tt.want)
			}
		})
	}
}

func TestViewQuery(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, query, want string }{
		{name: "default view", query: "", want: ""},
		{name: "sort and filter", query: "sort=name&missing=3", want: "?missing=3&sort=name"},
		{name: "search kept and escaped", query: "q=+the+matrix+", want: "?q=the+matrix"},
		{name: "unknown values dropped", query: "sort=x&missing=y&next=//evil", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			query, err := url.ParseQuery(tt.query)
			if err != nil {
				t.Fatalf("unable to parse '%s': %v", tt.query, err)
			}
			if got := viewQuery(query); got != tt.want {
				t.Errorf("viewQuery(%q) = %q, want %q", tt.query, got, tt.want)
			}
		})
	}
}
