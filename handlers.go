package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

type App struct {
	store *Store
	tmpl  *template.Template
	omdb  *OMDB
	hub   *Hub
}

type ctxKey string

const userKey ctxKey = "user"
const theaterKey ctxKey = "theater"

const sessionCookie = "movie_night_session"

type loginData struct {
	Error  string
	Invite string
}

type theatersData struct {
	Theaters []Theater
	Error    string
}

type pageData struct {
	LoggedIn    bool
	IsMember    bool
	Username    string
	TheaterID   int
	TheaterName string
	LoginURL    string
	Movies      []MovieRow
	Watched     []WatchedRow
}

type overviewData struct {
	Username    string
	TheaterID   int
	TheaterName string
	InviteCode  string
	Members     []MemberRow
	IsOwner     bool
	OwnerID     int
	Error       string
}

// --- auth ---

func (a *App) requireUser(next func(http.ResponseWriter, *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		if err == nil {
			user, err := a.store.GetSessionUser(r.Context(), cookie.Value)
			if err == nil {
				next(w, r.WithContext(context.WithValue(r.Context(), userKey, user)))
				return
			}
		}
		if r.Header.Get("HX-Request") == "true" {
			w.Header().Set("HX-Redirect", "/login")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
}

// optionalUser loads the current user into context when a valid session
// cookie is present, but never blocks the request — anonymous visitors
// continue with no user (currentUser(r).ID == 0). Used for read-only pages
// that anyone with the link may view.
func (a *App) optionalUser(next func(http.ResponseWriter, *http.Request)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cookie, err := r.Cookie(sessionCookie); err == nil {
			if user, err := a.store.GetSessionUser(r.Context(), cookie.Value); err == nil {
				r = r.WithContext(context.WithValue(r.Context(), userKey, user))
			}
		}
		next(w, r)
	})
}

// loadTheater reads {theaterID} from the path and stashes the Theater in
// context without any membership check — anyone with the link (or the id)
// may view it. Actions that mutate the board still go through
// requireTheaterMember. Pair with optionalUser so currentUser(r) is set when
// available.
func (a *App) loadTheater(next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		theaterID, err := strconv.Atoi(r.PathValue("theaterID"))
		if err != nil {
			http.Error(w, "bad theater id", http.StatusBadRequest)
			return
		}
		theater, err := a.store.GetTheater(r.Context(), theaterID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.NotFound(w, r)
				return
			}
			a.serverError(w, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), theaterKey, theater)))
	}
}

// requireTheaterMember reads {theaterID} from the path and confirms the
// current user belongs to it, stashing the Theater in context. Must be
// wrapped by requireUser so currentUser(r) is already populated.
func (a *App) requireTheaterMember(next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		theaterID, err := strconv.Atoi(r.PathValue("theaterID"))
		if err != nil {
			http.Error(w, "bad theater id", http.StatusBadRequest)
			return
		}
		ok, err := a.store.IsMember(r.Context(), theaterID, currentUser(r).ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		if !ok {
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Redirect", "/theaters")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			http.Redirect(w, r, "/theaters", http.StatusSeeOther)
			return
		}
		theater, err := a.store.GetTheater(r.Context(), theaterID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), theaterKey, theater)))
	}
}

func currentUser(r *http.Request) User {
	u, _ := r.Context().Value(userKey).(User)
	return u
}

func currentTheater(r *http.Request) Theater {
	t, _ := r.Context().Value(theaterKey).(Theater)
	return t
}

func (a *App) loginPage(w http.ResponseWriter, r *http.Request) {
	invite := strings.TrimSpace(r.URL.Query().Get("invite"))
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		if user, err := a.store.GetSessionUser(r.Context(), cookie.Value); err == nil {
			a.redirectAfterAuth(w, r, user.ID, invite)
			return
		}
	}
	a.render(w, "login.html", loginData{Invite: invite})
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	invite := strings.TrimSpace(r.FormValue("invite"))

	id, hash, err := a.store.GetUserCredentials(r.Context(), username)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		w.WriteHeader(http.StatusUnauthorized)
		a.render(w, "login.html", loginData{Error: "Invalid username or password.", Invite: invite})
		return
	}
	a.startSession(w, r, id, invite)
}

func (a *App) register(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	invite := strings.TrimSpace(r.FormValue("invite"))

	if username == "" || len(username) > 50 {
		w.WriteHeader(http.StatusBadRequest)
		a.render(w, "login.html", loginData{Error: "Username must be 1-50 characters.", Invite: invite})
		return
	}
	if len(password) < 4 {
		w.WriteHeader(http.StatusBadRequest)
		a.render(w, "login.html", loginData{Error: "Password must be at least 4 characters.", Invite: invite})
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		a.serverError(w, err)
		return
	}
	id, err := a.store.CreateUser(r.Context(), username, string(hash))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			w.WriteHeader(http.StatusConflict)
			a.render(w, "login.html", loginData{Error: "That username is already taken.", Invite: invite})
			return
		}
		a.serverError(w, err)
		return
	}
	a.startSession(w, r, id, invite)
}

func (a *App) startSession(w http.ResponseWriter, r *http.Request, userID int, invite string) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		a.serverError(w, err)
		return
	}
	token := hex.EncodeToString(buf)
	if err := a.store.CreateSession(r.Context(), token, userID); err != nil {
		a.serverError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   30 * 24 * 60 * 60,
	})
	a.redirectAfterAuth(w, r, userID, invite)
}

// redirectAfterAuth sends a freshly authenticated user straight into the
// theater they were invited to, joining them if needed. With no invite
// code it falls back to the normal root redirect.
func (a *App) redirectAfterAuth(w http.ResponseWriter, r *http.Request, userID int, invite string) {
	if invite != "" {
		theater, err := a.store.JoinTheaterByCode(r.Context(), invite, userID)
		if err == nil {
			http.Redirect(w, r, fmt.Sprintf("/t/%d/", theater.ID), http.StatusSeeOther)
			return
		}
		log.Printf("invite join %q: %v", invite, err)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		_ = a.store.DeleteSession(r.Context(), cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, MaxAge: -1,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// invite handles a shared invite link. Logged-in users join the theater
// immediately; logged-out visitors land on the read-only board so they can
// see the queue, with the invite code carried along so signing in from there
// still joins them.
func (a *App) invite(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(strings.ToLower(r.PathValue("code")))
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		if user, err := a.store.GetSessionUser(r.Context(), cookie.Value); err == nil {
			a.redirectAfterAuth(w, r, user.ID, code)
			return
		}
	}
	theater, err := a.store.GetTheaterByCode(r.Context(), code)
	if err != nil {
		// Unknown or bad code — fall back to the sign-in page.
		http.Redirect(w, r, "/login?invite="+url.QueryEscape(code), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/t/%d/?invite=%s", theater.ID, url.QueryEscape(code)), http.StatusSeeOther)
}

// --- pages ---

// rootRedirect sends a logged-in user straight to their theater if they
// belong to exactly one, otherwise to the theater picker.
func (a *App) rootRedirect(w http.ResponseWriter, r *http.Request) {
	theaters, err := a.store.ListUserTheaters(r.Context(), currentUser(r).ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if len(theaters) == 1 {
		http.Redirect(w, r, fmt.Sprintf("/t/%d/", theaters[0].ID), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/theaters", http.StatusSeeOther)
}

func (a *App) theatersPage(w http.ResponseWriter, r *http.Request) {
	theaters, err := a.store.ListUserTheaters(r.Context(), currentUser(r).ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "theaters.html", theatersData{Theaters: theaters})
}

func (a *App) createTheater(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > 100 {
		theaters, _ := a.store.ListUserTheaters(r.Context(), currentUser(r).ID)
		w.WriteHeader(http.StatusBadRequest)
		a.render(w, "theaters.html", theatersData{Theaters: theaters, Error: "Theater name must be 1-100 characters."})
		return
	}
	theater, err := a.store.CreateTheater(r.Context(), name, currentUser(r).ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/t/%d/", theater.ID), http.StatusSeeOther)
}

func (a *App) joinTheater(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(strings.ToLower(r.FormValue("code")))
	theater, err := a.store.JoinTheaterByCode(r.Context(), code, currentUser(r).ID)
	if err != nil {
		theaters, _ := a.store.ListUserTheaters(r.Context(), currentUser(r).ID)
		w.WriteHeader(http.StatusNotFound)
		a.render(w, "theaters.html", theatersData{Theaters: theaters, Error: "That invite code doesn't match any theater."})
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/t/%d/", theater.ID), http.StatusSeeOther)
}

func (a *App) index(w http.ResponseWriter, r *http.Request) {
	data, err := a.boardData(r)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "index.html", data)
}

// board re-renders the movie board for the requesting user — used both by
// the normal htmx swaps and by clients reacting to a websocket notification.
func (a *App) board(w http.ResponseWriter, r *http.Request) {
	a.renderBoard(w, r)
}

func (a *App) theaterOverview(w http.ResponseWriter, r *http.Request) {
	theater := currentTheater(r)
	members, err := a.store.ListMembers(r.Context(), theater.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "overview.html", overviewData{
		Username:    currentUser(r).Username,
		TheaterID:   theater.ID,
		TheaterName: theater.Name,
		InviteCode:  theater.InviteCode,
		Members:     members,
		IsOwner:     currentUser(r).ID == theater.CreatedBy,
		OwnerID:     theater.CreatedBy,
	})
}

// deleteTheater lets the theater's creator permanently delete it; this
// cascades to its members, movies, and votes.
func (a *App) deleteTheater(w http.ResponseWriter, r *http.Request) {
	theater := currentTheater(r)
	if currentUser(r).ID != theater.CreatedBy {
		http.Error(w, "only the theater owner can do that", http.StatusForbidden)
		return
	}
	if err := a.store.DeleteTheater(r.Context(), theater.ID); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, "/theaters", http.StatusSeeOther)
}

// removeMember lets the theater's creator remove another member, clearing
// their vote on any pending movie so it no longer counts toward the tally.
func (a *App) removeMember(w http.ResponseWriter, r *http.Request) {
	theater := currentTheater(r)
	if currentUser(r).ID != theater.CreatedBy {
		http.Error(w, "only the theater owner can do that", http.StatusForbidden)
		return
	}
	targetID, err := strconv.Atoi(r.PathValue("userID"))
	if err != nil {
		http.Error(w, "bad user id", http.StatusBadRequest)
		return
	}
	if targetID == theater.CreatedBy {
		http.Error(w, "the owner can't be removed", http.StatusBadRequest)
		return
	}
	if err := a.store.RemoveMember(r.Context(), theater.ID, targetID); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/t/%d/overview", theater.ID), http.StatusSeeOther)
}

func (a *App) addMovie(w http.ResponseWriter, r *http.Request) {
	title := strings.TrimSpace(r.FormValue("title"))
	imdbID := strings.TrimSpace(r.FormValue("imdbid"))
	year := strings.TrimSpace(r.FormValue("year"))
	poster := strings.TrimSpace(r.FormValue("poster"))
	mediaType, typeOK := parseMediaType(r.FormValue("type"))
	if typeOK && title != "" && len(title) <= 200 && len(imdbID) <= 20 && len(year) <= 20 && len(poster) <= 500 {
		details := a.lookupTitleDetails(r.Context(), mediaType, imdbID, title)
		if err := a.store.AddMovie(r.Context(), currentTheater(r).ID, title, imdbID, year, poster, mediaType, details, currentUser(r).ID); err != nil {
			a.serverError(w, err)
			return
		}
		a.hub.Broadcast()
	}
	a.renderBoard(w, r)
}

// lookupTitleDetails fetches Plot/Runtime/Genre/Director/Rating for a movie
// being added, cache-first like the search endpoint. It never fails the add
// — on a miss or an OMDb error, the movie is still added with these details
// left blank.
func (a *App) lookupTitleDetails(ctx context.Context, mediaType, imdbID, title string) TitleSearchResult {
	if a.omdb == nil {
		return TitleSearchResult{}
	}

	// Cache key: imdbID when we have one (exact), otherwise the
	// normalized title, matching the search cache's key style.
	key := imdbID
	if key == "" {
		key = cacheKey(mediaType, title, 1)
	}

	details, hit, err := a.store.GetCachedTitle(ctx, key)
	if err != nil {
		log.Printf("title cache read %q: %v", key, err)
	}
	if hit {
		return details
	}

	result, err := a.omdb.SearchTitle(ctx, imdbID, title, mediaType)
	if err != nil {
		log.Printf("omdb title lookup %q: %v", key, err)
		return TitleSearchResult{}
	}
	if result == nil {
		result = &TitleSearchResult{}
	}
	if err := a.store.CacheTitle(ctx, key, *result); err != nil {
		log.Printf("title cache write %q: %v", key, err)
	}
	return *result
}

// deleteMovie removes a pending movie. Only the person who added it, or the
// theater's creator, may do so.
func (a *App) deleteMovie(w http.ResponseWriter, r *http.Request) {
	movieID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad movie id", http.StatusBadRequest)
		return
	}
	theater := currentTheater(r)
	user := currentUser(r)
	deleted, err := a.store.DeleteMovie(r.Context(), theater.ID, movieID, user.ID, user.ID == theater.CreatedBy)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if !deleted {
		http.Error(w, "you can only remove a movie you added, unless you're the theater owner", http.StatusForbidden)
		return
	}
	a.hub.Broadcast()
	a.renderBoard(w, r)
}

type searchData struct {
	TheaterID int
	MediaType string
	Results   []SearchResult
	HasMore   bool
	NextPages int
	Message   string
}

// maxSearchPages caps how far "Show more" can go: 5 pages is 50 results.
const maxSearchPages = 5

// cacheKey normalizes a query so "The Matrix" and "the  matrix" share one
// cache entry. Movies on page 1 keep the bare key that was used before TV
// support and paging, so their existing cache entries still hit.
func cacheKey(mediaType, query string, page int) string {
	key := strings.ToLower(strings.Join(strings.Fields(query), " "))
	if mediaType != mediaMovie {
		key = mediaType + ":" + key
	}
	if page > 1 {
		key += "#page=" + strconv.Itoa(page)
	}
	return key
}

// cachedSearch returns one OMDb page of results, serving repeats from the
// Postgres cache so a repeat search never spends an API credit.
func (a *App) cachedSearch(ctx context.Context, query, mediaType string, page int) ([]SearchResult, error) {
	key := cacheKey(mediaType, query, page)

	results, hit, err := a.store.GetCachedSearch(ctx, key)
	if err != nil {
		log.Printf("search cache read %q: %v", key, err)
	}
	if hit {
		return results, nil
	}
	if a.omdb == nil {
		return nil, errSearchDisabled
	}
	results, err = a.omdb.Search(ctx, query, mediaType, page)
	if err != nil {
		return nil, err
	}
	if err := a.store.CacheSearch(ctx, key, results); err != nil {
		log.Printf("search cache write %q: %v", key, err)
	}
	return results, nil
}

var errSearchDisabled = errors.New("movie search is not configured")

// pagedResults is the set of matches shown so far, and whether OMDb may have
// more beyond the last page fetched.
type pagedResults struct {
	Results []SearchResult
	HasMore bool
}

// searchPages fetches OMDb pages 1..pages. It stops at the first short page,
// which means there is nothing further. A failure on a later page keeps what
// was already fetched rather than discarding it.
func (a *App) searchPages(ctx context.Context, query, mediaType string, pages int) (pagedResults, error) {
	var out pagedResults
	for page := 1; page <= pages; page++ {
		results, err := a.cachedSearch(ctx, query, mediaType, page)
		if err != nil {
			if page == 1 {
				return pagedResults{}, err
			}
			log.Printf("omdb search %q page %d: %v", query, page, err)
			return out, nil
		}
		out.Results = append(out.Results, results...)
		if len(results) < omdbPageSize {
			return out, nil
		}
	}
	out.HasMore = pages < maxSearchPages
	return out, nil
}

// parsePages reads the "pages" query value: how many pages of results to show.
func parsePages(s string) (int, bool) {
	if s == "" {
		return 1, true
	}
	pages, err := strconv.Atoi(s)
	if err != nil || pages < 1 || pages > maxSearchPages {
		return 0, false
	}
	return pages, true
}

func (a *App) search(w http.ResponseWriter, r *http.Request) {
	theaterID := currentTheater(r).ID
	mediaType, ok := parseMediaType(r.FormValue("type"))
	if !ok {
		http.Error(w, "bad media type", http.StatusBadRequest)
		return
	}
	pages, ok := parsePages(r.FormValue("pages"))
	if !ok {
		http.Error(w, "bad pages", http.StatusBadRequest)
		return
	}
	data := searchData{TheaterID: theaterID, MediaType: mediaType, NextPages: pages + 1}
	query := strings.TrimSpace(r.FormValue("title"))
	if len(query) < 2 {
		a.render(w, "search-results", data)
		return
	}

	found, err := a.searchPages(r.Context(), query, mediaType, pages)
	switch {
	case errors.Is(err, errSearchDisabled):
		data.Message = "Movie search is not configured — set OMDB_API_KEY in .env. You can still add the title as typed."
	case err != nil:
		log.Printf("omdb search %q: %v", query, err)
		data.Message = "Search failed — you can still add the title as typed."
	default:
		data.Results = found.Results
		data.HasMore = found.HasMore
	}
	a.render(w, "search-results", data)
}

func (a *App) vote(w http.ResponseWriter, r *http.Request) {
	movieID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad movie id", http.StatusBadRequest)
		return
	}
	if err := a.store.ToggleVote(r.Context(), currentTheater(r).ID, currentUser(r).ID, movieID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		a.serverError(w, err)
		return
	}
	a.hub.Broadcast()
	a.renderBoard(w, r)
}

func (a *App) markWatched(w http.ResponseWriter, r *http.Request) {
	movieID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad movie id", http.StatusBadRequest)
		return
	}
	if err := a.store.MarkWatched(r.Context(), currentTheater(r).ID, movieID); err != nil {
		a.serverError(w, err)
		return
	}
	a.hub.Broadcast()
	a.renderBoard(w, r)
}

// --- favorites ---

const (
	maxListNameLen  = 100
	maxFilmTitleLen = 200
	maxYearLen      = 20
	maxPosterLen    = 500
	maxImdbIDLen    = 20
	maxCommentLen   = 500
)

type favoritesData struct {
	Username  string
	Favorites []MovieRef
}

func (a *App) favoritesPage(w http.ResponseWriter, r *http.Request) {
	favorites, err := a.store.ListFavorites(r.Context(), currentUser(r).ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "favorites.html", favoritesData{Username: currentUser(r).Username, Favorites: favorites})
}

// toggleFavorite stars or unstars a movie for the current user. Favorites are
// personal, so no websocket broadcast is needed.
func (a *App) toggleFavorite(w http.ResponseWriter, r *http.Request) {
	movieID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad movie id", http.StatusBadRequest)
		return
	}
	if err := a.store.ToggleFavorite(r.Context(), currentTheater(r).ID, movieID, currentUser(r).ID); err != nil {
		a.serverError(w, err)
		return
	}
	a.renderBoard(w, r)
}

func (a *App) deleteFavorite(w http.ResponseWriter, r *http.Request) {
	favoriteID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad favorite id", http.StatusBadRequest)
		return
	}
	if err := a.store.DeleteFavorite(r.Context(), currentUser(r).ID, favoriteID); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, "/favorites", http.StatusSeeOther)
}

// --- lists ---

type listsData struct {
	UserID   int
	Username string
	Lists    []List
}

type listData struct {
	UserID   int
	Username string
	List     List
	IsOwner  bool
	Items    []ListItem
}

func (a *App) listsPage(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	lists, err := a.store.ListVisibleLists(r.Context(), user.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "lists.html", listsData{UserID: user.ID, Username: user.Username, Lists: lists})
}

func (a *App) createList(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > maxListNameLen {
		http.Error(w, "list name must be 1-100 characters", http.StatusBadRequest)
		return
	}
	isPublic := r.FormValue("public") != ""
	id, err := a.store.CreateList(r.Context(), currentUser(r).ID, name, isPublic)
	if err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d", id), http.StatusSeeOther)
}

// canViewList reports whether userID may see the list: its owner always, and
// any signed-in user when it is public.
func canViewList(list List, userID int) bool {
	return list.IsPublic || list.OwnerID == userID
}

// loadViewableList loads a list the current user may see. Private lists of
// other people look exactly like missing ones.
func (a *App) loadViewableList(w http.ResponseWriter, r *http.Request) (List, bool) {
	listID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad list id", http.StatusBadRequest)
		return List{}, false
	}
	list, err := a.store.GetList(r.Context(), listID)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return List{}, false
	}
	if err != nil {
		a.serverError(w, err)
		return List{}, false
	}
	if !canViewList(list, currentUser(r).ID) {
		http.NotFound(w, r)
		return List{}, false
	}
	return list, true
}

// listPage shows a list to anyone who may view it, with each item's comments.
func (a *App) listPage(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadViewableList(w, r)
	if !ok {
		return
	}
	items, err := a.store.ListListItems(r.Context(), list.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	comments, err := a.store.ListListComments(r.Context(), list.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	commentsByItem := make(map[int][]ListComment, len(items))
	for _, c := range comments {
		commentsByItem[c.ItemID] = append(commentsByItem[c.ItemID], c)
	}
	for i := range items {
		items[i].Comments = commentsByItem[items[i].ID]
	}
	user := currentUser(r)
	a.render(w, "list.html", listData{
		UserID:   user.ID,
		Username: user.Username,
		List:     list,
		IsOwner:  list.OwnerID == user.ID,
		Items:    items,
	})
}

func (a *App) addListComment(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadViewableList(w, r)
	if !ok {
		return
	}
	itemID, err := strconv.Atoi(r.PathValue("itemID"))
	if err != nil {
		http.Error(w, "bad item id", http.StatusBadRequest)
		return
	}
	body := strings.TrimSpace(r.FormValue("body"))
	if body == "" || len(body) > maxCommentLen {
		http.Error(w, "comment must be 1-500 characters", http.StatusBadRequest)
		return
	}
	added, err := a.store.AddListComment(r.Context(), list.ID, itemID, currentUser(r).ID, body)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if !added {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d", list.ID), http.StatusSeeOther)
}

// updateListComment lets a comment's author change its text.
func (a *App) updateListComment(w http.ResponseWriter, r *http.Request) {
	listID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad list id", http.StatusBadRequest)
		return
	}
	commentID, err := strconv.Atoi(r.PathValue("commentID"))
	if err != nil {
		http.Error(w, "bad comment id", http.StatusBadRequest)
		return
	}
	body := strings.TrimSpace(r.FormValue("body"))
	if body == "" || len(body) > maxCommentLen {
		http.Error(w, "comment must be 1-500 characters", http.StatusBadRequest)
		return
	}
	updated, err := a.store.UpdateListComment(r.Context(), listID, commentID, currentUser(r).ID, body)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if !updated {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d", listID), http.StatusSeeOther)
}

// deleteListComment lets a comment's author remove it. Owners of the list
// can't delete other people's comments; that keeps the rule simple.
func (a *App) deleteListComment(w http.ResponseWriter, r *http.Request) {
	listID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad list id", http.StatusBadRequest)
		return
	}
	commentID, err := strconv.Atoi(r.PathValue("commentID"))
	if err != nil {
		http.Error(w, "bad comment id", http.StatusBadRequest)
		return
	}
	deleted, err := a.store.DeleteListComment(r.Context(), listID, commentID, currentUser(r).ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if !deleted {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d", listID), http.StatusSeeOther)
}

// loadOwnedList loads a list for a mutating request. Only the owner may change
// a list, so the handler maps the returned status to a response.
func (a *App) loadOwnedList(w http.ResponseWriter, r *http.Request) (List, bool) {
	listID, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad list id", http.StatusBadRequest)
		return List{}, false
	}
	list, err := a.store.GetList(r.Context(), listID)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return List{}, false
	}
	if err != nil {
		a.serverError(w, err)
		return List{}, false
	}
	if list.OwnerID != currentUser(r).ID {
		http.Error(w, "only the list owner can change it", http.StatusForbidden)
		return List{}, false
	}
	return list, true
}

func (a *App) updateList(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadOwnedList(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > maxListNameLen {
		http.Error(w, "list name must be 1-100 characters", http.StatusBadRequest)
		return
	}
	isPublic := r.FormValue("public") != ""
	if err := a.store.UpdateList(r.Context(), list.ID, name, isPublic); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d", list.ID), http.StatusSeeOther)
}

func (a *App) deleteList(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadOwnedList(w, r)
	if !ok {
		return
	}
	if err := a.store.DeleteList(r.Context(), list.ID); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, "/lists", http.StatusSeeOther)
}

type listSearchData struct {
	ListID    int
	MediaType string
	Results   []SearchResult
	HasMore   bool
	NextPages int
	Message   string
}

// listSearch renders OMDb matches for the list's add-a-movie box. Only the
// owner can add, so only the owner gets results.
func (a *App) listSearch(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadOwnedList(w, r)
	if !ok {
		return
	}
	mediaType, ok := parseMediaType(r.FormValue("type"))
	if !ok {
		http.Error(w, "bad media type", http.StatusBadRequest)
		return
	}
	pages, ok := parsePages(r.FormValue("pages"))
	if !ok {
		http.Error(w, "bad pages", http.StatusBadRequest)
		return
	}
	data := listSearchData{ListID: list.ID, MediaType: mediaType, NextPages: pages + 1}
	query := strings.TrimSpace(r.FormValue("title"))
	if len(query) < 2 {
		a.render(w, "list-search-results", data)
		return
	}
	found, err := a.searchPages(r.Context(), query, mediaType, pages)
	switch {
	case errors.Is(err, errSearchDisabled):
		data.Message = "Movie search is not configured — set OMDB_API_KEY in .env, or use the manual form below."
	case err != nil:
		log.Printf("list omdb search %q: %v", query, err)
		data.Message = "Search failed — use the manual form below."
	default:
		data.Results = found.Results
		data.HasMore = found.HasMore
	}
	a.render(w, "list-search-results", data)
}

func (a *App) addListItem(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadOwnedList(w, r)
	if !ok {
		return
	}
	title := strings.TrimSpace(r.FormValue("title"))
	year := strings.TrimSpace(r.FormValue("year"))
	poster := strings.TrimSpace(r.FormValue("poster"))
	imdbID := strings.TrimSpace(r.FormValue("imdbid"))
	mediaType, ok := parseMediaType(r.FormValue("type"))
	if !ok {
		http.Error(w, "bad media type", http.StatusBadRequest)
		return
	}
	if title == "" || len(title) > maxFilmTitleLen || len(year) > maxYearLen ||
		len(poster) > maxPosterLen || len(imdbID) > maxImdbIDLen {
		http.Error(w, "title must be 1-200 characters, year at most 20, poster at most 500", http.StatusBadRequest)
		return
	}
	details := a.lookupTitleDetails(r.Context(), mediaType, imdbID, title)
	if err := a.store.AddListItem(r.Context(), list.ID, title, year, poster, mediaType, details); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d", list.ID), http.StatusSeeOther)
}

func (a *App) deleteListItem(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadOwnedList(w, r)
	if !ok {
		return
	}
	itemID, err := strconv.Atoi(r.PathValue("itemID"))
	if err != nil {
		http.Error(w, "bad item id", http.StatusBadRequest)
		return
	}
	if err := a.store.DeleteListItem(r.Context(), list.ID, itemID); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d", list.ID), http.StatusSeeOther)
}

// --- helpers ---

func (a *App) boardData(r *http.Request) (pageData, error) {
	user := currentUser(r)
	theater := currentTheater(r)
	isMember := false
	if user.ID != 0 {
		ok, err := a.store.IsMember(r.Context(), theater.ID, user.ID)
		if err != nil {
			return pageData{}, err
		}
		isMember = ok
	}
	movies, err := a.store.ListMovies(r.Context(), theater.ID, user.ID)
	if err != nil {
		return pageData{}, err
	}
	watched, err := a.store.ListWatched(r.Context(), theater.ID)
	if err != nil {
		return pageData{}, err
	}
	// Carry an invite code (if the visitor arrived via one) into the sign-in
	// link so authenticating from the read-only view still joins the theater.
	loginURL := "/login"
	if invite := strings.TrimSpace(r.URL.Query().Get("invite")); invite != "" {
		loginURL = "/login?invite=" + url.QueryEscape(invite)
	}
	return pageData{
		LoggedIn:    user.ID != 0,
		IsMember:    isMember,
		Username:    user.Username,
		TheaterID:   theater.ID,
		TheaterName: theater.Name,
		LoginURL:    loginURL,
		Movies:      movies,
		Watched:     watched,
	}, nil
}

func (a *App) renderBoard(w http.ResponseWriter, r *http.Request) {
	data, err := a.boardData(r)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "movie-board", data)
}

func (a *App) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := a.tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

func (a *App) serverError(w http.ResponseWriter, err error) {
	log.Printf("server error: %v", err)
	http.Error(w, "something went wrong", http.StatusInternalServerError)
}
