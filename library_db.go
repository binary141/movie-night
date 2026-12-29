package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// Library kinds, as stored in libraries.kind.
const (
	libraryPlex   = "plex"
	libraryCustom = "custom"
)

// plexLibraryName is the name of the library filled by Plex sync.
const plexLibraryName = "Plex"

// syncLogEvery is how many stored items pass between sync progress logs.
const syncLogEvery = 100

// maxLibraryResults caps how many library entries one page shows. Narrow the
// list with search if a library is bigger than this.
const maxLibraryResults = 1000

// Library is a collection of titles that are available to watch.
type Library struct {
	ID        int
	Name      string
	Kind      string
	CreatedBy int        // 0 for synced libraries, or when the creator is gone
	SyncedAt  *time.Time // nil until the first sync
	Count     int
}

// Custom reports whether people edit this library's titles by hand.
func (l Library) Custom() bool { return l.Kind == libraryCustom }

// LibraryItem is one movie or show in a library.
type LibraryItem struct {
	ID            int
	ExternalKey   string   // id on the synced server, empty for custom items
	Section       string   // server section holding it, empty for custom items
	Sections      []string // every section holding this title, set when duplicates are merged
	MediaType     string   // mediaMovie or mediaSeries
	Title         string
	Year          string
	IMDbID        string
	ContentRating string
	Rating        string
	Runtime       string
	Genres        string
	Director      string
	Summary       string
	Thumb         string // Plex poster path, fetched through the app
	Poster        string // poster URL the browser can load directly
}

// ImageURL is where the browser loads the item's poster from, if it has one.
func (i LibraryItem) ImageURL() string {
	if i.Poster != "" {
		return i.Poster
	}
	if i.Thumb != "" {
		return plexThumbURL + i.ExternalKey
	}
	return ""
}

// plexThumbURL is the route that serves a synced Plex poster.
const plexThumbURL = "/plex/thumb/"

// LibrarySection is a server section seen in the last sync.
type LibrarySection struct {
	Name     string
	Excluded bool
}

const selectLibraries = `SELECT l.id, l.name, l.kind, COALESCE(l.created_by, 0), l.synced_at,
	(SELECT count(*) FROM library_items i WHERE i.library_id = l.id)
	FROM libraries l`

func scanLibrary(row pgx.Row) (Library, error) {
	var l Library
	err := row.Scan(&l.ID, &l.Name, &l.Kind, &l.CreatedBy, &l.SyncedAt, &l.Count)
	return l, err
}

// Libraries returns every library by name.
func (s *Store) Libraries(ctx context.Context) ([]Library, error) {
	rows, err := s.pool.Query(ctx, selectLibraries+` ORDER BY lower(l.name), l.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Library, error) { return scanLibrary(row) })
}

// GetLibrary returns pgx.ErrNoRows when there is no such library.
func (s *Store) GetLibrary(ctx context.Context, id int) (Library, error) {
	return scanLibrary(s.pool.QueryRow(ctx, selectLibraries+` WHERE l.id = $1`, id))
}

// EnsurePlexLibrary creates the Plex library if it doesn't exist yet.
func (s *Store) EnsurePlexLibrary(ctx context.Context) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO libraries (name, kind) VALUES ($1, $2) ON CONFLICT (kind) WHERE kind = 'plex' DO NOTHING`,
		plexLibraryName, libraryPlex)
	return err
}

func (s *Store) CreateCustomLibrary(ctx context.Context, name string, userID int) (int, error) {
	var id int
	err := s.pool.QueryRow(ctx,
		`INSERT INTO libraries (name, kind, created_by) VALUES ($1, $2, $3) RETURNING id`,
		name, libraryCustom, userID).Scan(&id)
	return id, err
}

// DeleteLibrary removes a custom library and its items.
func (s *Store) DeleteLibrary(ctx context.Context, id int) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM libraries WHERE id = $1 AND kind = $2`, id, libraryCustom)
	return err
}

// ReplaceLibraryItems swaps a synced library's contents for items and records
// when the sync happened. It runs in one transaction so readers never see a
// half sync.
func (s *Store) ReplaceLibraryItems(ctx context.Context, libraryID int, items []LibraryItem) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	slog.Debug("library store starting", "library", libraryID, "items", len(items))
	if _, err := tx.Exec(ctx, `DELETE FROM library_items WHERE library_id = $1`, libraryID); err != nil {
		return err
	}
	for i, m := range items {
		if _, err := tx.Exec(ctx,
			`INSERT INTO library_items (library_id, external_key, section, media_type, title, year, imdb_id, content_rating, rating, runtime, genres, director, summary, thumb)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			libraryID, m.ExternalKey, m.Section, m.MediaType, m.Title, m.Year, m.IMDbID, m.ContentRating,
			m.Rating, m.Runtime, m.Genres, m.Director, m.Summary, m.Thumb); err != nil {
			return err
		}
		if stored := i + 1; stored%syncLogEvery == 0 && stored < len(items) {
			slog.Debug("library store progress", "stored", stored, "of", len(items))
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE libraries SET synced_at = now() WHERE id = $1`, libraryID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AddLibraryItems adds titles to a custom library in one transaction and
// returns how many were new. A title already there, by IMDb id or by type,
// title and year, is skipped.
func (s *Store) AddLibraryItems(ctx context.Context, libraryID int, items []LibraryItem) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	added := 0
	for _, m := range items {
		tag, err := tx.Exec(ctx,
			`INSERT INTO library_items (library_id, media_type, title, year, imdb_id, content_rating, rating, runtime, genres, director, summary, poster)
			 SELECT $1::int, $2::text, $3::text, $4::text, $5::text, $6::text, $7::text, $8::text, $9::text, $10::text, $11::text, $12::text
			 WHERE NOT EXISTS (
			   SELECT 1 FROM library_items WHERE library_id = $1 AND $5::text <> '' AND imdb_id = $5::text)
			 ON CONFLICT DO NOTHING`,
			libraryID, m.MediaType, m.Title, m.Year, m.IMDbID, m.ContentRating,
			m.Rating, m.Runtime, m.Genres, m.Director, m.Summary, m.Poster)
		if err != nil {
			return 0, err
		}
		added += int(tag.RowsAffected())
	}
	return added, tx.Commit(ctx)
}

// CopyLibraryItems copies the chosen items of one library into a custom
// library and returns how many were new. Synced posters are kept as the URL of
// the app's proxy route.
func (s *Store) CopyLibraryItems(ctx context.Context, fromID, toID int, itemIDs []int) (int, error) {
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO library_items (library_id, media_type, title, year, imdb_id, content_rating, rating, runtime, genres, director, summary, poster)
		 SELECT DISTINCT ON (s.media_type, COALESCE(NULLIF(s.imdb_id, ''), lower(s.title) || '|' || s.year))
		        $2::int, s.media_type, s.title, s.year, s.imdb_id, s.content_rating, s.rating, s.runtime, s.genres, s.director, s.summary,
		        CASE WHEN s.poster = '' AND s.thumb <> '' THEN $4::text || s.external_key ELSE s.poster END
		 FROM library_items s
		 WHERE s.library_id = $1 AND s.id = ANY($3)
		   AND NOT EXISTS (
		     SELECT 1 FROM library_items d WHERE d.library_id = $2 AND s.imdb_id <> '' AND d.imdb_id = s.imdb_id)
		 ORDER BY s.media_type, COALESCE(NULLIF(s.imdb_id, ''), lower(s.title) || '|' || s.year), s.id
		 ON CONFLICT DO NOTHING`,
		fromID, toID, itemIDs, plexThumbURL)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// CopyListToLibrary adds every title on a list to a custom library. It returns
// how many were added and how many were skipped as already there.
func (s *Store) CopyListToLibrary(ctx context.Context, listID, libraryID int) (int, int, error) {
	var copied, skipped int
	err := s.pool.QueryRow(ctx,
		`WITH added AS (
		   INSERT INTO library_items (library_id, media_type, title, year, imdb_id, content_rating, rating, runtime, genres, director, summary, poster)
		   SELECT DISTINCT ON (i.media_type, COALESCE(NULLIF(i.imdb_id, ''), lower(i.title) || '|' || i.year))
		          $2::int, i.media_type, i.title, i.year, i.imdb_id, i.rated, i.imdb_rating, i.runtime, i.genre, i.director, i.plot, i.poster
		   FROM list_items i
		   WHERE i.list_id = $1
		     AND NOT EXISTS (
		       SELECT 1 FROM library_items d WHERE d.library_id = $2 AND i.imdb_id <> '' AND d.imdb_id = i.imdb_id)
		   ORDER BY i.media_type, COALESCE(NULLIF(i.imdb_id, ''), lower(i.title) || '|' || i.year), i.id
		   ON CONFLICT DO NOTHING
		   RETURNING 1
		 )
		 SELECT (SELECT count(*) FROM added), (SELECT count(*) FROM list_items WHERE list_id = $1) - (SELECT count(*) FROM added)`,
		listID, libraryID).Scan(&copied, &skipped)
	return copied, skipped, err
}

func (s *Store) DeleteLibraryItem(ctx context.Context, libraryID, itemID int) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM library_items WHERE id = $1 AND library_id = $2`, itemID, libraryID)
	return err
}

// LibraryItems returns a library's titles that contain query (all of them when
// query is empty), ordered by title without any leading article, leaving out excluded sections. An empty
// mediaType means both movies and shows. It fetches one extra row so the caller can tell when the list was cut short.
func (s *Store) LibraryItems(ctx context.Context, libraryID int, query, mediaType string) ([]LibraryItem, error) {
	pattern := "%" + likeEscaper.Replace(query) + "%"
	rows, err := s.pool.Query(ctx,
		`SELECT s.id, s.external_key, s.section, s.media_type, s.title, s.year, s.imdb_id, s.content_rating, s.rating,
		        s.runtime, s.genres, s.director, s.summary, s.thumb, s.poster
		 FROM library_items s
		 WHERE s.library_id = $1
		   AND s.title ILIKE $2
		   AND s.media_type = COALESCE(NULLIF($3::text, ''), s.media_type)
		   AND s.section NOT IN (SELECT section FROM library_excluded_sections WHERE library_id = $1)
		 -- "The Matrix" sorts under M.
		 ORDER BY regexp_replace(lower(s.title), '^(the|a|an)[[:space:]]+', ''), lower(s.title), s.year, s.id
		 LIMIT $4`, libraryID, pattern, mediaType, maxLibraryResults+1)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (LibraryItem, error) {
		var m LibraryItem
		err := row.Scan(&m.ID, &m.ExternalKey, &m.Section, &m.MediaType, &m.Title, &m.Year, &m.IMDbID,
			&m.ContentRating, &m.Rating, &m.Runtime, &m.Genres, &m.Director, &m.Summary, &m.Thumb, &m.Poster)
		return m, err
	})
}

// ListItemLibraries returns, for each item on the list, the names of the
// libraries that have it. A title matches on IMDb id, or on type, title and
// year. A library entry with no year (such as from a CSV) matches any year.
func (s *Store) ListItemLibraries(ctx context.Context, listID int) (map[int][]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT i.id, l.name
		 FROM list_items i
		 JOIN libraries l ON EXISTS (
		   SELECT 1 FROM library_items m
		   WHERE m.library_id = l.id
		     AND ((i.imdb_id <> '' AND m.imdb_id = i.imdb_id)
		       OR (m.media_type = i.media_type AND lower(m.title) = lower(i.title) AND m.year IN (i.year, ''))))
		 WHERE i.list_id = $1
		 ORDER BY lower(l.name), l.id`, listID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	libraries := make(map[int][]string)
	for rows.Next() {
		var itemID int
		var name string
		if err := rows.Scan(&itemID, &name); err != nil {
			return nil, err
		}
		libraries[itemID] = append(libraries[itemID], name)
	}
	return libraries, rows.Err()
}

// PlexThumbPath returns the stored poster path for a Plex item, or false if it
// isn't in the synced library or has no poster.
func (s *Store) PlexThumbPath(ctx context.Context, ratingKey string) (string, bool, error) {
	var thumb string
	err := s.pool.QueryRow(ctx,
		`SELECT i.thumb FROM library_items i JOIN libraries l ON l.id = i.library_id
		 WHERE l.kind = $1 AND i.external_key = $2`, libraryPlex, ratingKey).Scan(&thumb)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return thumb, thumb != "", nil
}

// LibrarySections returns every section seen in the last sync, sorted, with
// whether it is excluded.
func (s *Store) LibrarySections(ctx context.Context, libraryID int) ([]LibrarySection, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT i.section, EXISTS (SELECT 1 FROM library_excluded_sections e WHERE e.library_id = $1 AND e.section = i.section)
		 FROM (SELECT DISTINCT section FROM library_items WHERE library_id = $1 AND section <> '') i
		 ORDER BY i.section`, libraryID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[LibrarySection])
}

// SetExcludedSections replaces a library's set of excluded sections.
func (s *Store) SetExcludedSections(ctx context.Context, libraryID int, excluded []string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `DELETE FROM library_excluded_sections WHERE library_id = $1`, libraryID); err != nil {
		return err
	}
	for _, name := range excluded {
		if _, err := tx.Exec(ctx,
			`INSERT INTO library_excluded_sections (library_id, section) VALUES ($1, $2)`, libraryID, name); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
