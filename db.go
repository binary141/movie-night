package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `
CREATE TABLE IF NOT EXISTS users (
	id SERIAL PRIMARY KEY,
	username TEXT UNIQUE NOT NULL,
	password_hash TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS search_cache (
	query TEXT PRIMARY KEY,
	results JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS title_cache (
	key TEXT PRIMARY KEY,
	result JSONB NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS sessions (
	token TEXT PRIMARY KEY,
	user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Lists are the app's only feature. Public means visible to every signed-in user.
CREATE TABLE IF NOT EXISTS lists (
	id SERIAL PRIMARY KEY,
	owner_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	is_public BOOLEAN NOT NULL DEFAULT false,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- People a list is shared with. The owner is lists.owner_id and has no row here.
CREATE TABLE IF NOT EXISTS list_members (
	list_id INT NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
	user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	role TEXT NOT NULL CHECK (role IN ('viewer', 'editor')),
	PRIMARY KEY (list_id, user_id)
);

CREATE TABLE IF NOT EXISTS list_items (
	id SERIAL PRIMARY KEY,
	list_id INT NOT NULL REFERENCES lists(id) ON DELETE CASCADE,
	title TEXT NOT NULL,
	year TEXT NOT NULL DEFAULT '',
	poster TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (list_id, title, year)
);

ALTER TABLE list_items ADD COLUMN IF NOT EXISTS imdb_id TEXT NOT NULL DEFAULT '';
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS rated TEXT NOT NULL DEFAULT '';
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS runtime TEXT NOT NULL DEFAULT '';
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS genre TEXT NOT NULL DEFAULT '';
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS director TEXT NOT NULL DEFAULT '';
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS plot TEXT NOT NULL DEFAULT '';
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS imdb_rating TEXT NOT NULL DEFAULT '';

-- media_type is 'movie' or 'series' (OMDb's names).
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS media_type TEXT NOT NULL DEFAULT 'movie';
-- NULL for titles added before this was recorded, or whose adder was deleted.
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS added_by INT REFERENCES users(id) ON DELETE SET NULL;
ALTER TABLE list_items DROP CONSTRAINT IF EXISTS list_items_list_id_title_year_key;
CREATE UNIQUE INDEX IF NOT EXISTS list_items_list_title_year_type ON list_items (list_id, title, year, media_type);

-- A library is a collection of titles people own. A 'plex' library is filled by
-- syncing; a 'custom' one is edited by hand. All libraries are visible to
-- every signed-in user.
CREATE TABLE IF NOT EXISTS libraries (
	id SERIAL PRIMARY KEY,
	name TEXT NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('plex', 'custom')),
	created_by INT REFERENCES users(id) ON DELETE SET NULL,
	synced_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS libraries_name ON libraries (lower(name));
CREATE UNIQUE INDEX IF NOT EXISTS libraries_one_plex ON libraries (kind) WHERE kind = 'plex';

-- external_key is the item's id on the server it was synced from, and empty for
-- items in custom libraries. section is the server's own grouping (a Plex
-- library section). Synced rows are replaced wholesale on each sync.
CREATE TABLE IF NOT EXISTS library_items (
	id SERIAL PRIMARY KEY,
	library_id INT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
	external_key TEXT NOT NULL DEFAULT '',
	section TEXT NOT NULL DEFAULT '',
	media_type TEXT NOT NULL DEFAULT 'movie',
	title TEXT NOT NULL,
	year TEXT NOT NULL DEFAULT '',
	imdb_id TEXT NOT NULL DEFAULT '',
	content_rating TEXT NOT NULL DEFAULT '',
	rating TEXT NOT NULL DEFAULT '',
	runtime TEXT NOT NULL DEFAULT '',
	genres TEXT NOT NULL DEFAULT '',
	director TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	thumb TEXT NOT NULL DEFAULT '',
	poster TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS library_items_library ON library_items (library_id);
CREATE INDEX IF NOT EXISTS library_items_imdb ON library_items (imdb_id) WHERE imdb_id <> '';
CREATE UNIQUE INDEX IF NOT EXISTS library_items_manual ON library_items (library_id, media_type, lower(title), year) WHERE external_key = '';

-- Server sections left out of search, the gallery and imports.
CREATE TABLE IF NOT EXISTS library_excluded_sections (
	library_id INT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
	section TEXT NOT NULL,
	PRIMARY KEY (library_id, section)
);

-- One-time move of the Plex-only tables used before libraries existed.
DO $$
DECLARE
	plex_id INT;
BEGIN
	IF to_regclass('plex_movies') IS NULL THEN
		RETURN;
	END IF;

	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS content_rating TEXT NOT NULL DEFAULT '';
	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS rating TEXT NOT NULL DEFAULT '';
	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS runtime TEXT NOT NULL DEFAULT '';
	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS genres TEXT NOT NULL DEFAULT '';
	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS director TEXT NOT NULL DEFAULT '';
	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS summary TEXT NOT NULL DEFAULT '';
	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS media_type TEXT NOT NULL DEFAULT 'movie';
	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS library TEXT NOT NULL DEFAULT '';
	ALTER TABLE plex_movies ADD COLUMN IF NOT EXISTS thumb TEXT NOT NULL DEFAULT '';

	-- Plex may never have been used, in which case there is nothing to keep.
	IF EXISTS (SELECT 1 FROM plex_movies) THEN
		INSERT INTO libraries (name, kind) VALUES ('Plex', 'plex') RETURNING id INTO plex_id;

		INSERT INTO library_items (library_id, external_key, section, media_type, title, year, imdb_id,
			content_rating, rating, runtime, genres, director, summary, thumb)
		SELECT plex_id, rating_key, library, media_type, title, year, imdb_id,
			content_rating, rating, runtime, genres, director, summary, thumb
		FROM plex_movies;

		IF to_regclass('plex_sync') IS NOT NULL THEN
			UPDATE libraries SET synced_at = (SELECT synced_at FROM plex_sync WHERE id = 1) WHERE id = plex_id;
		END IF;
		IF to_regclass('plex_excluded_libraries') IS NOT NULL THEN
			INSERT INTO library_excluded_sections (library_id, section)
			SELECT plex_id, library FROM plex_excluded_libraries;
		END IF;
	END IF;

	DROP TABLE plex_movies;
	DROP TABLE IF EXISTS plex_sync;
	DROP TABLE IF EXISTS plex_excluded_libraries;
END $$;

CREATE TABLE IF NOT EXISTS list_item_reactions (
	list_item_id INT NOT NULL REFERENCES list_items(id) ON DELETE CASCADE,
	user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	reaction TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (list_item_id, user_id, reaction)
);

CREATE TABLE IF NOT EXISTS list_comments (
	id SERIAL PRIMARY KEY,
	list_item_id INT NOT NULL REFERENCES list_items(id) ON DELETE CASCADE,
	user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	body TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
`

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, schema)
	return err
}

type Store struct {
	pool *pgxpool.Pool
}

type User struct {
	ID       int
	Username string
}

// ListItem is a movie or show on a list. Details are copied from OMDb when the item is
// added, so the list can show it without another OMDb call later.
type ListItem struct {
	ID         int
	Title      string
	MediaType  string
	Year       string
	Poster     string
	ImdbID     string
	Rated      string
	Runtime    string
	Genre      string
	Director   string
	Plot       string
	ImdbRating string
	CreatedAt  time.Time // when it was added to the list
	AddedBy    string    // username of who added it, empty if unknown
	Comments   []ListComment
	Reactions  reactionsData
	// InLibraries names the libraries holding this title, set by the list page.
	InLibraries []string
}

// ListComment is a note on a list item, e.g. "we should get the director's cut".
type ListComment struct {
	ID        int
	ItemID    int
	UserID    int
	Username  string
	Body      string
	CreatedAt time.Time
}

// likeEscaper escapes user text for use inside a LIKE or ILIKE pattern.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// titleSortKey is the SQL that alphabetizes a "title" column, ignoring a
// leading article so "The Matrix" sorts under M.
const titleSortKey = `regexp_replace(lower(title), '^(the|a|an)[[:space:]]+', '')`

// Orders a list's titles can be shown in. The default is the order added.
const (
	sortAdded      = ""
	sortName       = "name"
	sortNameDesc   = "name-desc"
	sortYearOldest = "year"
	sortYearNewest = "year-desc"
)

// Roles a user can hold on a list, lowest to highest. The first two are stored
// in list_members; roleOwner comes from lists.owner_id.
const (
	roleViewer = "viewer"
	roleEditor = "editor"
	roleOwner  = "owner"
)

type List struct {
	ID        int
	OwnerID   int
	OwnerName string
	Name      string
	IsPublic  bool
	Count     int // titles on the list; set by ListVisibleLists and the list page
	// Access is the current user's role on the list: roleOwner, roleEditor,
	// roleViewer, or empty when they have no access. Set by the list loaders.
	Access string
}

// ListMember is a person a list is shared with.
type ListMember struct {
	UserID   int
	Username string
	Role     string
}

func (s *Store) CreateUser(ctx context.Context, username, passwordHash string) (int, error) {
	var id int
	err := s.pool.QueryRow(ctx,
		`INSERT INTO users (username, password_hash) VALUES ($1, $2) RETURNING id`,
		username, passwordHash).Scan(&id)
	return id, err
}

func (s *Store) GetUserCredentials(ctx context.Context, username string) (id int, hash string, err error) {
	err = s.pool.QueryRow(ctx,
		`SELECT id, password_hash FROM users WHERE username = $1`, username).Scan(&id, &hash)
	return id, hash, err
}

func (s *Store) CreateSession(ctx context.Context, token string, userID int) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO sessions (token, user_id) VALUES ($1, $2)`, token, userID)
	return err
}

func (s *Store) GetSessionUser(ctx context.Context, token string) (User, error) {
	var u User
	err := s.pool.QueryRow(ctx,
		`SELECT u.id, u.username FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.token = $1 AND s.created_at > now() - interval '30 days'`,
		token).Scan(&u.ID, &u.Username)
	return u, err
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE token = $1`, token)
	return err
}

// GetCachedSearch returns cached OMDb results for a normalized query.
// Empty result sets are cached too — "no matches" also costs an API credit.
func (s *Store) GetCachedSearch(ctx context.Context, query string) ([]SearchResult, bool, error) {
	var results []SearchResult
	err := s.pool.QueryRow(ctx,
		`SELECT results FROM search_cache WHERE query = $1`,
		query).Scan(&results)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return results, true, nil
}

func (s *Store) CacheSearch(ctx context.Context, query string, results []SearchResult) error {
	data, err := json.Marshal(results)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO search_cache (query, results) VALUES ($1, $2::jsonb)
		 ON CONFLICT (query) DO UPDATE SET results = EXCLUDED.results, created_at = now()`,
		query, string(data))
	return err
}

// GetCachedTitle returns a cached OMDb title lookup for a normalized key
// (imdbID, or lowercased title when no id is known).
func (s *Store) GetCachedTitle(ctx context.Context, key string) (TitleSearchResult, bool, error) {
	var result TitleSearchResult
	err := s.pool.QueryRow(ctx,
		`SELECT result FROM title_cache WHERE key = $1`,
		key).Scan(&result)
	if errors.Is(err, pgx.ErrNoRows) {
		return TitleSearchResult{}, false, nil
	}
	if err != nil {
		return TitleSearchResult{}, false, err
	}
	return result, true, nil
}

func (s *Store) CacheTitle(ctx context.Context, key string, result TitleSearchResult) error {
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO title_cache (key, result) VALUES ($1, $2::jsonb)
		 ON CONFLICT (key) DO UPDATE SET result = EXCLUDED.result, created_at = now()`,
		key, string(data))
	return err
}

func (s *Store) CreateList(ctx context.Context, ownerID int, name string, isPublic bool) (int, error) {
	var id int
	err := s.pool.QueryRow(ctx,
		`INSERT INTO lists (owner_id, name, is_public) VALUES ($1, $2, $3) RETURNING id`,
		ownerID, name, isPublic).Scan(&id)
	return id, err
}

// ListVisibleLists returns the lists the user owns, then those shared with
// them, then public lists from everyone else.
func (s *Store) ListVisibleLists(ctx context.Context, userID int) ([]List, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT l.id, l.owner_id, u.username, l.name, l.is_public,
		        CASE WHEN l.owner_id = $1 THEN $2 ELSE COALESCE(m.role, '') END,
		        (SELECT count(*) FROM list_items i WHERE i.list_id = l.id)
		 FROM lists l
		 JOIN users u ON u.id = l.owner_id
		 LEFT JOIN list_members m ON m.list_id = l.id AND m.user_id = $1
		 WHERE l.id IN (
		     SELECT id FROM lists WHERE owner_id = $1
		     UNION SELECT id FROM lists WHERE is_public
		     UNION SELECT list_id FROM list_members WHERE user_id = $1)
		 ORDER BY (l.owner_id = $1) DESC, (m.role IS NOT NULL) DESC, l.name, l.id`,
		userID, roleOwner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var lists []List
	for rows.Next() {
		var l List
		if err := rows.Scan(&l.ID, &l.OwnerID, &l.OwnerName, &l.Name, &l.IsPublic, &l.Access, &l.Count); err != nil {
			return nil, err
		}
		lists = append(lists, l)
	}
	return lists, rows.Err()
}

func (s *Store) GetList(ctx context.Context, listID int) (List, error) {
	var l List
	err := s.pool.QueryRow(ctx,
		`SELECT l.id, l.owner_id, u.username, l.name, l.is_public FROM lists l
		 JOIN users u ON u.id = l.owner_id
		 WHERE l.id = $1`, listID).
		Scan(&l.ID, &l.OwnerID, &l.OwnerName, &l.Name, &l.IsPublic)
	return l, err
}

func (s *Store) UpdateList(ctx context.Context, listID int, name string, isPublic bool) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE lists SET name = $2, is_public = $3 WHERE id = $1`, listID, name, isPublic)
	return err
}

// DeleteList removes the list and its items.
func (s *Store) DeleteList(ctx context.Context, listID int) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM lists WHERE id = $1`, listID)
	return err
}

// ListListItems returns the list's titles in the given order, one of the sort
// constants. Titles with no year go last when sorting by year.
func (s *Store) ListListItems(ctx context.Context, listID int, order string) ([]ListItem, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, title, year, poster, media_type, imdb_id, rated, runtime, genre, director, plot, imdb_rating, created_at,
		        COALESCE((SELECT username FROM users WHERE users.id = list_items.added_by), '')
		 FROM list_items
		 WHERE list_id = $1
		 ORDER BY
		   CASE WHEN $2::text = $3::text THEN NULLIF(year, '') END ASC NULLS LAST,
		   CASE WHEN $2::text = $4::text THEN NULLIF(year, '') END DESC NULLS LAST,
		   CASE WHEN $2::text = $5::text THEN `+titleSortKey+` END DESC,
		   CASE WHEN $2::text <> '' THEN `+titleSortKey+` END,
		   created_at, id`, listID, order, sortYearOldest, sortYearNewest, sortNameDesc)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []ListItem
	for rows.Next() {
		var m ListItem
		if err := rows.Scan(&m.ID, &m.Title, &m.Year, &m.Poster, &m.MediaType, &m.ImdbID, &m.Rated, &m.Runtime,
			&m.Genre, &m.Director, &m.Plot, &m.ImdbRating, &m.CreatedAt, &m.AddedBy); err != nil {
			return nil, err
		}
		items = append(items, m)
	}
	return items, rows.Err()
}

// AddListItem adds a movie to the list; adding one that is already there is a
// no-op, so the first person to add it stays credited.
func (s *Store) AddListItem(ctx context.Context, listID, userID int, title, year, poster, mediaType string, details TitleSearchResult) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO list_items (list_id, title, year, poster, media_type, imdb_id, rated, runtime, genre, director, plot, imdb_rating, added_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		 ON CONFLICT (list_id, title, year, media_type) DO NOTHING`,
		listID, title, year, poster, mediaType,
		details.ImdbID, details.Rated, details.Runtime, details.Genre, details.Director, details.Plot, details.ImdbRating, userID)
	return err
}

func (s *Store) DeleteListItem(ctx context.Context, listID, itemID int) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM list_items WHERE id = $1 AND list_id = $2`, itemID, listID)
	return err
}

// ListListComments returns every comment on the list, oldest first. The handler
// groups them under their items.
func (s *Store) ListListComments(ctx context.Context, listID int) ([]ListComment, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT c.id, c.list_item_id, c.user_id, u.username, c.body, c.created_at
		 FROM list_comments c
		 JOIN list_items i ON i.id = c.list_item_id
		 JOIN users u ON u.id = c.user_id
		 WHERE i.list_id = $1
		 ORDER BY c.created_at, c.id`, listID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var comments []ListComment
	for rows.Next() {
		var c ListComment
		if err := rows.Scan(&c.ID, &c.ItemID, &c.UserID, &c.Username, &c.Body, &c.CreatedAt); err != nil {
			return nil, err
		}
		comments = append(comments, c)
	}
	return comments, rows.Err()
}

// AddListComment reports false when the item isn't on this list.
func (s *Store) AddListComment(ctx context.Context, listID, itemID, userID int, body string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO list_comments (list_item_id, user_id, body)
		 SELECT i.id, $3::int, $4::text FROM list_items i WHERE i.id = $2 AND i.list_id = $1`,
		listID, itemID, userID, body)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// UpdateListComment changes the body of a comment only when userID wrote it, on
// this list. Reports false when there was no such comment to update.
func (s *Store) UpdateListComment(ctx context.Context, listID, commentID, userID int, body string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE list_comments c SET body = $4
		 FROM list_items i
		 WHERE c.id = $2 AND c.list_item_id = i.id AND i.list_id = $1 AND c.user_id = $3`,
		listID, commentID, userID, body)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// DeleteListComment only deletes a comment its author wrote, on this list.
func (s *Store) DeleteListComment(ctx context.Context, listID, commentID, userID int) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM list_comments c USING list_items i
		 WHERE c.id = $2 AND c.list_item_id = i.id AND i.list_id = $1 AND c.user_id = $3`,
		listID, commentID, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ListMemberRole returns the user's role from list_members, or "" when the list
// isn't shared with them.
func (s *Store) ListMemberRole(ctx context.Context, listID, userID int) (string, error) {
	var role string
	err := s.pool.QueryRow(ctx,
		`SELECT role FROM list_members WHERE list_id = $1 AND user_id = $2`, listID, userID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return role, err
}

func (s *Store) ListMembers(ctx context.Context, listID int) ([]ListMember, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.user_id, u.username, m.role FROM list_members m
		 JOIN users u ON u.id = m.user_id
		 WHERE m.list_id = $1
		 ORDER BY lower(u.username), m.user_id`, listID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []ListMember
	for rows.Next() {
		var m ListMember
		if err := rows.Scan(&m.UserID, &m.Username, &m.Role); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// SetListMember shares the list with the user, or changes their role if it is
// already shared with them.
func (s *Store) SetListMember(ctx context.Context, listID, userID int, role string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO list_members (list_id, user_id, role) VALUES ($1, $2, $3)
		 ON CONFLICT (list_id, user_id) DO UPDATE SET role = EXCLUDED.role`,
		listID, userID, role)
	return err
}

func (s *Store) RemoveListMember(ctx context.Context, listID, userID int) error {
	_, err := s.pool.Exec(ctx,
		`DELETE FROM list_members WHERE list_id = $1 AND user_id = $2`, listID, userID)
	return err
}

// UserIDByUsername returns pgx.ErrNoRows when no user has that username.
func (s *Store) UserIDByUsername(ctx context.Context, username string) (int, error) {
	var id int
	err := s.pool.QueryRow(ctx, `SELECT id FROM users WHERE username = $1`, username).Scan(&id)
	return id, err
}

// SearchShareCandidates returns up to limit usernames that start with prefix
// (ignoring case), leaving out the list's owner and anyone it is already shared
// with.
func (s *Store) SearchShareCandidates(ctx context.Context, listID, ownerID int, prefix string, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT username FROM users
		 WHERE username ILIKE $1
		   AND id <> $2
		   AND id NOT IN (SELECT user_id FROM list_members WHERE list_id = $3)
		 ORDER BY lower(username), id
		 LIMIT $4`,
		likeEscaper.Replace(prefix)+"%", ownerID, listID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	usernames := make([]string, 0, limit)
	for rows.Next() {
		var username string
		if err := rows.Scan(&username); err != nil {
			return nil, err
		}
		usernames = append(usernames, username)
	}
	return usernames, rows.Err()
}
