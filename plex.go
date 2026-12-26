package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Plex library section types, and the Plex "type" query value for each kind of
// item (1 = movie, 2 = show).
const (
	plexMovieSection = "movie"
	plexShowSection  = "show"
	plexMovieQuery   = "1"
	plexShowQuery    = "2"
)

// plexIMDbPrefix marks the IMDb id in a Plex item's Guid list, e.g. "imdb://tt0133093".
const plexIMDbPrefix = "imdb://"

// Plex reads the movie library of one Plex server.
type Plex struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewPlex returns nil when Plex isn't configured, so callers can treat the
// feature as off.
func NewPlex(baseURL, token string) *Plex {
	if baseURL == "" || token == "" {
		return nil
	}
	return &Plex{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		client:  &http.Client{Timeout: 30 * time.Second},
	}
}

// PlexMovie is one movie or TV show in the Plex library, with the metadata Plex already
// has for it. Plex's poster is stored as a path and fetched through the app,
// since it needs the server token.
type PlexMovie struct {
	MediaType     string   // mediaMovie or mediaSeries
	Library       string   // name of the Plex library section it's in
	Libraries     []string // every library holding this title, set when duplicates are merged
	RatingKey     string
	Title         string
	Year          string
	IMDbID        string
	ContentRating string
	Rating        string
	Runtime       string
	Genres        string
	Director      string
	Summary       string
	Thumb         string
}

// getJSON fetches a Plex API path and decodes the JSON body into out.
func (p *Plex) getJSON(ctx context.Context, path string, query url.Values, out any) error {
	u := p.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", p.token)
	start := time.Now()
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Log the path only: the query is harmless, but the token never goes in a log.
	slog.Debug("plex request", "path", path, "status", resp.StatusCode, "wait", time.Since(start).Round(time.Millisecond))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("plex %s: status %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ListLibrary returns every movie and TV show in the server's movie and show
// sections, each tagged with its media type.
func (p *Plex) ListLibrary(ctx context.Context) ([]PlexMovie, error) {
	var sections struct {
		MediaContainer struct {
			Directory []struct {
				Key   string `json:"key"`
				Title string `json:"title"`
				Type  string `json:"type"`
			} `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if err := p.getJSON(ctx, "/library/sections", nil, &sections); err != nil {
		return nil, fmt.Errorf("listing plex libraries: %w", err)
	}
	slog.Debug("plex sections found", "count", len(sections.MediaContainer.Directory))

	var movies []PlexMovie
	for _, dir := range sections.MediaContainer.Directory {
		var mediaType, itemType string
		switch dir.Type {
		case plexMovieSection:
			mediaType, itemType = mediaMovie, plexMovieQuery
		case plexShowSection:
			mediaType, itemType = mediaSeries, plexShowQuery
		default:
			slog.Debug("plex section skipped", "key", dir.Key, "library", dir.Title, "type", dir.Type)
			continue
		}
		slog.Debug("plex section read starting", "key", dir.Key, "library", dir.Title, "type", dir.Type)
		sectionStart := time.Now()
		var body struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey     string  `json:"ratingKey"`
					Title         string  `json:"title"`
					Year          int     `json:"year"`
					ContentRating string  `json:"contentRating"`
					Rating        float64 `json:"rating"`
					Duration      int64   `json:"duration"` // milliseconds
					Summary       string  `json:"summary"`
					Thumb         string  `json:"thumb"`
					Genre         []struct {
						Tag string `json:"tag"`
					} `json:"Genre"`
					Director []struct {
						Tag string `json:"tag"`
					} `json:"Director"`
					// Plex sends a legacy agent guid as a top-level string under "guid".
					// Go matches keys case-insensitively, so it needs its own field
					// to keep it from being decoded into the Guid list below.
					LegacyGuid string `json:"guid"`
					Guid       []struct {
						ID string `json:"id"`
					} `json:"Guid"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		query := url.Values{"type": {itemType}, "includeGuids": {"1"}}
		if err := p.getJSON(ctx, "/library/sections/"+url.PathEscape(dir.Key)+"/all", query, &body); err != nil {
			return nil, fmt.Errorf("reading plex library %s: %w", dir.Key, err)
		}
		withoutIMDb := 0
		for _, m := range body.MediaContainer.Metadata {
			movie := PlexMovie{
				MediaType:     mediaType,
				Library:       dir.Title,
				RatingKey:     m.RatingKey,
				Title:         m.Title,
				ContentRating: m.ContentRating,
				Summary:       m.Summary,
				Thumb:         m.Thumb,
				Genres:        joinTags(m.Genre),
				Director:      joinTags(m.Director),
			}
			if m.Year != 0 {
				movie.Year = fmt.Sprint(m.Year)
			}
			if m.Rating != 0 {
				movie.Rating = strconv.FormatFloat(m.Rating, 'f', 1, 64)
			}
			if m.Duration > 0 {
				movie.Runtime = fmt.Sprintf("%d min", m.Duration/int64(time.Minute/time.Millisecond))
			}
			movie.IMDbID = imdbIDFromGuids(m.LegacyGuid, m.Guid)
			if movie.IMDbID == "" {
				withoutIMDb++
			}
			movies = append(movies, movie)
		}
		slog.Debug("plex section read",
			"library", dir.Title,
			"items", len(body.MediaContainer.Metadata),
			"without_imdb_id", withoutIMDb,
			"total_so_far", len(movies),
			"elapsed", time.Since(sectionStart).Round(time.Millisecond))
	}
	return movies, nil
}

// imdbIDFromGuids finds a movie's IMDb id among its guids. Newer Plex agents
// list "imdb://tt…" in the Guid array; older ones put
// "com.plexapp.agents.imdb://tt…?lang=en" in the legacy guid string.
func imdbIDFromGuids(legacy string, guids []struct {
	ID string `json:"id"`
}) string {
	for _, g := range guids {
		if id, ok := strings.CutPrefix(g.ID, plexIMDbPrefix); ok {
			return id
		}
	}
	if _, after, ok := strings.Cut(legacy, plexIMDbPrefix); ok {
		id, _, _ := strings.Cut(after, "?")
		return id
	}
	return ""
}

// joinTags turns Plex's tag objects into a comma-separated list.
func joinTags(tags []struct {
	Tag string `json:"tag"`
}) string {
	names := make([]string, 0, len(tags))
	for _, t := range tags {
		if t.Tag != "" {
			names = append(names, t.Tag)
		}
	}
	return strings.Join(names, ", ")
}

// Image fetches a Plex image path (such as a poster) and returns its body and
// content type. The caller must close the body.
func (p *Plex) Image(ctx context.Context, path string) (io.ReadCloser, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+path, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-Plex-Token", p.token)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, "", fmt.Errorf("plex image %s: status %d", path, resp.StatusCode)
	}
	return resp.Body, resp.Header.Get("Content-Type"), nil
}

// PlexLibrary is a Plex library section seen in the last sync.
type PlexLibrary struct {
	Name     string
	Excluded bool
}
