package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `
CREATE TABLE IF NOT EXISTS users (
	id SERIAL PRIMARY KEY,
	username TEXT UNIQUE NOT NULL,
	password_hash TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS theaters (
	id SERIAL PRIMARY KEY,
	name TEXT NOT NULL,
	invite_code TEXT UNIQUE NOT NULL,
	created_by INT NOT NULL REFERENCES users(id),
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS theater_members (
	theater_id INT NOT NULL REFERENCES theaters(id) ON DELETE CASCADE,
	user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	joined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (theater_id, user_id)
);

CREATE TABLE IF NOT EXISTS movies (
	id SERIAL PRIMARY KEY,
	title TEXT NOT NULL,
	year TEXT NOT NULL DEFAULT '',
	poster TEXT NOT NULL DEFAULT '',
	added_by INT NOT NULL REFERENCES users(id),
	watched BOOLEAN NOT NULL DEFAULT false,
	watched_at TIMESTAMPTZ,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE movies ADD COLUMN IF NOT EXISTS year TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN IF NOT EXISTS poster TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN IF NOT EXISTS theater_id INT REFERENCES theaters(id) ON DELETE CASCADE;
ALTER TABLE movies ADD COLUMN IF NOT EXISTS imdb_id TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN IF NOT EXISTS rated TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN IF NOT EXISTS runtime TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN IF NOT EXISTS genre TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN IF NOT EXISTS director TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN IF NOT EXISTS plot TEXT NOT NULL DEFAULT '';
ALTER TABLE movies ADD COLUMN IF NOT EXISTS imdb_rating TEXT NOT NULL DEFAULT '';

-- user_id is part of the primary key: each user has at most one active
-- vote per theater (see backfillTheaters, which upgrades the PK to
-- (user_id, theater_id) once theater_id is backfilled).
CREATE TABLE IF NOT EXISTS votes (
	user_id INT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	movie_id INT NOT NULL REFERENCES movies(id) ON DELETE CASCADE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE votes ADD COLUMN IF NOT EXISTS theater_id INT REFERENCES theaters(id) ON DELETE CASCADE;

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

-- Favorites store a snapshot of the movie's title/year/poster rather than a
-- reference to movies(id), so they survive the movie leaving a theater's queue.
CREATE TABLE IF NOT EXISTS favorites (
	id SERIAL PRIMARY KEY,
	user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	title TEXT NOT NULL,
	year TEXT NOT NULL DEFAULT '',
	poster TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (user_id, title, year)
);

-- Lists are not theater-scoped: a public list is visible to every signed-in user.
CREATE TABLE IF NOT EXISTS lists (
	id SERIAL PRIMARY KEY,
	owner_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	is_public BOOLEAN NOT NULL DEFAULT false,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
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

-- TV shows: media_type is 'movie' or 'series' (OMDb's names). Favorites and list
-- items are unique per type so a film and a show with the same title can coexist.
ALTER TABLE movies ADD COLUMN IF NOT EXISTS media_type TEXT NOT NULL DEFAULT 'movie';
ALTER TABLE favorites ADD COLUMN IF NOT EXISTS media_type TEXT NOT NULL DEFAULT 'movie';
ALTER TABLE list_items ADD COLUMN IF NOT EXISTS media_type TEXT NOT NULL DEFAULT 'movie';
CREATE TABLE IF NOT EXISTS list_comments (
	id SERIAL PRIMARY KEY,
	list_item_id INT NOT NULL REFERENCES list_items(id) ON DELETE CASCADE,
	user_id INT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	body TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE favorites DROP CONSTRAINT IF EXISTS favorites_user_id_title_year_key;
ALTER TABLE list_items DROP CONSTRAINT IF EXISTS list_items_list_id_title_year_key;
CREATE UNIQUE INDEX IF NOT EXISTS favorites_user_title_year_type ON favorites (user_id, title, year, media_type);
CREATE UNIQUE INDEX IF NOT EXISTS list_items_list_title_year_type ON list_items (list_id, title, year, media_type);
`

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, schema); err != nil {
		return err
	}
	return backfillTheaters(ctx, pool)
}

// backfillTheaters is a one-time upgrade step for installs that predate
// theaters: it creates a "General" theater, makes every existing user a
// member, assigns all existing movies/votes to it, and tightens
// theater_id to NOT NULL (including widening the votes primary key to
// (user_id, theater_id)). It no-ops on every subsequent boot once
// votes.theater_id is already NOT NULL.
func backfillTheaters(ctx context.Context, pool *pgxpool.Pool) error {
	var alreadyMigrated bool
	err := pool.QueryRow(ctx,
		`SELECT is_nullable = 'NO' FROM information_schema.columns
		 WHERE table_name = 'votes' AND column_name = 'theater_id'`).Scan(&alreadyMigrated)
	if err != nil {
		return err
	}
	if alreadyMigrated {
		return nil
	}

	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	code, err := randomCode()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO theaters (name, invite_code, created_by)
		 SELECT 'General', $1, (SELECT id FROM users ORDER BY id LIMIT 1)
		 WHERE NOT EXISTS (SELECT 1 FROM theaters) AND EXISTS (SELECT 1 FROM users)`,
		code); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO theater_members (theater_id, user_id)
		 SELECT (SELECT id FROM theaters ORDER BY id LIMIT 1), id FROM users
		 ON CONFLICT DO NOTHING`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE movies SET theater_id = (SELECT id FROM theaters ORDER BY id LIMIT 1) WHERE theater_id IS NULL`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE votes SET theater_id = (SELECT id FROM theaters ORDER BY id LIMIT 1) WHERE theater_id IS NULL`); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `ALTER TABLE movies ALTER COLUMN theater_id SET NOT NULL`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE votes ALTER COLUMN theater_id SET NOT NULL`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE votes DROP CONSTRAINT votes_pkey`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE votes ADD CONSTRAINT votes_pkey PRIMARY KEY (user_id, theater_id)`); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// randomCode returns a short random invite code shared by theaters'
// invite_code and used as a fallback default when none exists yet.
func randomCode() (string, error) {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

type Store struct {
	pool *pgxpool.Pool
}

type User struct {
	ID       int
	Username string
}

type Theater struct {
	ID         int
	Name       string
	InviteCode string
	CreatedBy  int
}

type MovieRow struct {
	ID         int
	Title      string
	MediaType  string
	ImdbID     string
	Year       string
	Poster     string
	Rated      string
	Runtime    string
	Genre      string
	Director   string
	Plot       string
	ImdbRating string
	AddedBy    string
	Votes      int
	VotedByMe  bool
	Favorited  bool
	AddedAt    time.Time
	CanDelete  bool
}

// MovieRef is a snapshot of a movie's display fields, used for favorites and
// list items.
type MovieRef struct {
	ID        int
	Title     string
	MediaType string
	Year      string
	Poster    string
}

// ListItem is a movie or show on a list. Details are copied from OMDb when the item is
// added, the same way movies on a theater's board are.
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
	Comments   []ListComment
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

type List struct {
	ID        int
	OwnerID   int
	OwnerName string
	Name      string
	IsPublic  bool
}

type WatchedRow struct {
	Title     string
	WatchedAt time.Time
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

func (s *Store) AddMovie(ctx context.Context, theaterID int, title, imdbID, year, poster, mediaType string, details TitleSearchResult, userID int) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO movies (theater_id, title, imdb_id, year, poster, rated, runtime, genre, director, plot, imdb_rating, added_by, media_type)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		theaterID, title, imdbID, year, poster,
		details.Rated, details.Runtime, details.Genre, details.Director, details.Plot, details.ImdbRating,
		userID, mediaType)
	return err
}

// ListMovies returns the pending movies for a theater. CanDelete is true when
// currentUserID either added the movie or created the theater — the only two
// people allowed to remove it.
func (s *Store) ListMovies(ctx context.Context, theaterID, currentUserID int) ([]MovieRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.id, m.title, m.imdb_id, m.year, m.poster,
		        m.rated, m.runtime, m.genre, m.director, m.plot, m.imdb_rating, u.username,
		        count(v.user_id) AS votes,
		        coalesce(bool_or(v.user_id = $1), false) AS voted_by_me,
		        EXISTS (SELECT 1 FROM favorites f WHERE f.user_id = $1 AND f.title = m.title AND f.year = m.year AND f.media_type = m.media_type) AS favorited,
		        m.media_type,
		        m.created_at,
		        (m.added_by = $1 OR t.created_by = $1) AS can_delete
		 FROM movies m
		 JOIN users u ON u.id = m.added_by
		 JOIN theaters t ON t.id = m.theater_id
		 LEFT JOIN votes v ON v.movie_id = m.id AND v.theater_id = m.theater_id
		 WHERE NOT m.watched AND m.theater_id = $2
		 GROUP BY m.id, u.username, t.created_by
		 ORDER BY votes DESC, m.created_at ASC`, currentUserID, theaterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var movies []MovieRow
	for rows.Next() {
		var m MovieRow
		if err := rows.Scan(&m.ID, &m.Title, &m.ImdbID, &m.Year, &m.Poster,
			&m.Rated, &m.Runtime, &m.Genre, &m.Director, &m.Plot, &m.ImdbRating,
			&m.AddedBy, &m.Votes, &m.VotedByMe, &m.Favorited, &m.MediaType, &m.AddedAt, &m.CanDelete); err != nil {
			return nil, err
		}
		movies = append(movies, m)
	}
	return movies, rows.Err()
}

func (s *Store) ListWatched(ctx context.Context, theaterID int) ([]WatchedRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT title, watched_at FROM movies WHERE watched AND theater_id = $1 ORDER BY watched_at DESC LIMIT 10`,
		theaterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var watched []WatchedRow
	for rows.Next() {
		var w WatchedRow
		if err := rows.Scan(&w.Title, &w.WatchedAt); err != nil {
			return nil, err
		}
		watched = append(watched, w)
	}
	return watched, rows.Err()
}

func (s *Store) CreateTheater(ctx context.Context, name string, creatorID int) (Theater, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Theater{}, err
	}
	defer tx.Rollback(ctx)

	var t Theater
	t.Name = name
	t.CreatedBy = creatorID
	for attempt := 0; attempt < 5; attempt++ {
		code, err := randomCode()
		if err != nil {
			return Theater{}, err
		}
		err = tx.QueryRow(ctx,
			`INSERT INTO theaters (name, invite_code, created_by) VALUES ($1, $2, $3) RETURNING id, invite_code`,
			name, code, creatorID).Scan(&t.ID, &t.InviteCode)
		if err == nil {
			break
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			continue // invite code collision, try again
		}
		return Theater{}, err
	}
	if t.ID == 0 {
		return Theater{}, errors.New("could not generate a unique invite code")
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO theater_members (theater_id, user_id) VALUES ($1, $2)`, t.ID, creatorID); err != nil {
		return Theater{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Theater{}, err
	}
	return t, nil
}

func (s *Store) JoinTheaterByCode(ctx context.Context, code string, userID int) (Theater, error) {
	var t Theater
	err := s.pool.QueryRow(ctx,
		`SELECT id, name, invite_code FROM theaters WHERE invite_code = $1`, code).
		Scan(&t.ID, &t.Name, &t.InviteCode)
	if err != nil {
		return Theater{}, err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO theater_members (theater_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		t.ID, userID)
	if err != nil {
		return Theater{}, err
	}
	return t, nil
}

// GetTheaterByCode resolves an invite code to its theater without joining
// anyone — used to send a logged-out visitor to the read-only board.
func (s *Store) GetTheaterByCode(ctx context.Context, code string) (Theater, error) {
	var t Theater
	err := s.pool.QueryRow(ctx,
		`SELECT id, name, invite_code, created_by FROM theaters WHERE invite_code = $1`, code).
		Scan(&t.ID, &t.Name, &t.InviteCode, &t.CreatedBy)
	return t, err
}

func (s *Store) ListUserTheaters(ctx context.Context, userID int) ([]Theater, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT t.id, t.name, t.invite_code FROM theaters t
		 JOIN theater_members tm ON tm.theater_id = t.id
		 WHERE tm.user_id = $1
		 ORDER BY t.name`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var theaters []Theater
	for rows.Next() {
		var t Theater
		if err := rows.Scan(&t.ID, &t.Name, &t.InviteCode); err != nil {
			return nil, err
		}
		theaters = append(theaters, t)
	}
	return theaters, rows.Err()
}

type MemberRow struct {
	UserID   int
	Username string
	JoinedAt time.Time
}

func (s *Store) ListMembers(ctx context.Context, theaterID int) ([]MemberRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT u.id, u.username, tm.joined_at FROM theater_members tm
		 JOIN users u ON u.id = tm.user_id
		 WHERE tm.theater_id = $1
		 ORDER BY tm.joined_at ASC`, theaterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []MemberRow
	for rows.Next() {
		var m MemberRow
		if err := rows.Scan(&m.UserID, &m.Username, &m.JoinedAt); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

func (s *Store) IsMember(ctx context.Context, theaterID, userID int) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM theater_members WHERE theater_id = $1 AND user_id = $2)`,
		theaterID, userID).Scan(&ok)
	return ok, err
}

func (s *Store) GetTheater(ctx context.Context, theaterID int) (Theater, error) {
	var t Theater
	err := s.pool.QueryRow(ctx,
		`SELECT id, name, invite_code, created_by FROM theaters WHERE id = $1`, theaterID).
		Scan(&t.ID, &t.Name, &t.InviteCode, &t.CreatedBy)
	return t, err
}

// DeleteTheater removes the theater and cascades to its members, movies,
// and votes.
func (s *Store) DeleteTheater(ctx context.Context, theaterID int) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM theaters WHERE id = $1`, theaterID)
	return err
}

// RemoveMember drops a user from a theater and clears their vote there, so
// they no longer count toward any pending movie's tally.
func (s *Store) RemoveMember(ctx context.Context, theaterID, userID int) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx,
		`DELETE FROM votes WHERE theater_id = $1 AND user_id = $2`, theaterID, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM theater_members WHERE theater_id = $1 AND user_id = $2`, theaterID, userID); err != nil {
		return err
	}
	return tx.Commit(ctx)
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

// ToggleVote removes the user's vote if it is already on this movie,
// otherwise moves their single vote (within this theater) to it. The
// primary key on votes (user_id, theater_id) guarantees one vote per user
// per theater no matter what.
func (s *Store) ToggleVote(ctx context.Context, theaterID, userID, movieID int) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx,
		`DELETE FROM votes WHERE user_id = $1 AND movie_id = $2 AND theater_id = $3`, userID, movieID, theaterID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		_, err = tx.Exec(ctx,
			`INSERT INTO votes (user_id, movie_id, theater_id)
			 SELECT $1, $2, $3 WHERE EXISTS (SELECT 1 FROM movies WHERE id = $2 AND theater_id = $3 AND NOT watched)
			 ON CONFLICT (user_id, theater_id) DO UPDATE SET movie_id = EXCLUDED.movie_id, created_at = now()`,
			userID, movieID, theaterID)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// DeleteMovie removes a pending movie, cascading to its votes. It only
// deletes when the caller added the movie or created the theater (isOwner),
// reporting back whether a row actually matched so the handler can tell
// "not allowed" apart from other failures.
func (s *Store) DeleteMovie(ctx context.Context, theaterID, movieID, userID int, isOwner bool) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM movies WHERE id = $1 AND theater_id = $2 AND (added_by = $3 OR $4)`,
		movieID, theaterID, userID, isOwner)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// MarkWatched flags the movie and clears this theater's votes to start the
// next round.
func (s *Store) MarkWatched(ctx context.Context, theaterID, movieID int) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx,
		`UPDATE movies SET watched = true, watched_at = now() WHERE id = $1 AND theater_id = $2 AND NOT watched`,
		movieID, theaterID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM votes WHERE theater_id = $1`, theaterID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ToggleFavorite removes the user's favorite for this movie if present,
// otherwise adds a snapshot of it. The movie must belong to the theater.
func (s *Store) ToggleFavorite(ctx context.Context, theaterID, movieID, userID int) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx,
		`DELETE FROM favorites f USING movies m
		 WHERE m.id = $1 AND m.theater_id = $2 AND f.user_id = $3 AND f.title = m.title AND f.year = m.year AND f.media_type = m.media_type`,
		movieID, theaterID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		_, err = tx.Exec(ctx,
			`INSERT INTO favorites (user_id, title, year, poster, media_type)
			 SELECT $3, title, year, poster, media_type FROM movies WHERE id = $1 AND theater_id = $2
			 ON CONFLICT (user_id, title, year, media_type) DO NOTHING`,
			movieID, theaterID, userID)
		if err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) ListFavorites(ctx context.Context, userID int) ([]MovieRef, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, title, year, poster, media_type FROM favorites
		 WHERE user_id = $1
		 ORDER BY title, year, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var favorites []MovieRef
	for rows.Next() {
		var f MovieRef
		if err := rows.Scan(&f.ID, &f.Title, &f.Year, &f.Poster, &f.MediaType); err != nil {
			return nil, err
		}
		favorites = append(favorites, f)
	}
	return favorites, rows.Err()
}

// DeleteFavorite only removes a favorite owned by userID; a non-matching id is
// a no-op.
func (s *Store) DeleteFavorite(ctx context.Context, userID, favoriteID int) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM favorites WHERE id = $1 AND user_id = $2`, favoriteID, userID)
	return err
}

func (s *Store) CreateList(ctx context.Context, ownerID int, name string, isPublic bool) (int, error) {
	var id int
	err := s.pool.QueryRow(ctx,
		`INSERT INTO lists (owner_id, name, is_public) VALUES ($1, $2, $3) RETURNING id`,
		ownerID, name, isPublic).Scan(&id)
	return id, err
}

// ListVisibleLists returns the user's own lists followed by public lists from
// everyone else.
func (s *Store) ListVisibleLists(ctx context.Context, userID int) ([]List, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT l.id, l.owner_id, u.username, l.name, l.is_public FROM lists l
		 JOIN users u ON u.id = l.owner_id
		 WHERE l.owner_id = $1 OR l.is_public
		 ORDER BY (l.owner_id = $1) DESC, l.name, l.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var lists []List
	for rows.Next() {
		var l List
		if err := rows.Scan(&l.ID, &l.OwnerID, &l.OwnerName, &l.Name, &l.IsPublic); err != nil {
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

func (s *Store) ListListItems(ctx context.Context, listID int) ([]ListItem, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, title, year, poster, media_type, imdb_id, rated, runtime, genre, director, plot, imdb_rating
		 FROM list_items
		 WHERE list_id = $1
		 ORDER BY created_at, id`, listID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []ListItem
	for rows.Next() {
		var m ListItem
		if err := rows.Scan(&m.ID, &m.Title, &m.Year, &m.Poster, &m.MediaType, &m.ImdbID, &m.Rated, &m.Runtime,
			&m.Genre, &m.Director, &m.Plot, &m.ImdbRating); err != nil {
			return nil, err
		}
		items = append(items, m)
	}
	return items, rows.Err()
}

// AddListItem adds a movie to the list; adding one that is already there is a
// no-op.
func (s *Store) AddListItem(ctx context.Context, listID int, title, year, poster, mediaType string, details TitleSearchResult) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO list_items (list_id, title, year, poster, media_type, imdb_id, rated, runtime, genre, director, plot, imdb_rating)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		 ON CONFLICT (list_id, title, year, media_type) DO NOTHING`,
		listID, title, year, poster, mediaType,
		details.ImdbID, details.Rated, details.Runtime, details.Genre, details.Director, details.Plot, details.ImdbRating)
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
