package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"
)

type App struct {
	store *Store
	tmpl  *template.Template
	omdb  *OMDB
	plex  *Plex // nil when Plex isn't configured
	// registrationCode must be entered to create an account. Empty means anyone
	// can register.
	registrationCode string
}

type ctxKey string

const userKey ctxKey = "user"

const sessionCookie = "movie_night_session"

type loginData struct {
	Error        string
	CodeRequired bool // show the registration code field
}

// authPage is the sign-in page data, with an optional error message.
func (a *App) authPage(message string) loginData {
	return loginData{Error: message, CodeRequired: a.registrationCode != ""}
}

// requireUser redirects anonymous visitors to the sign-in page (or, for htmx
// requests, asks the browser to navigate there).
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

func currentUser(r *http.Request) User {
	u, _ := r.Context().Value(userKey).(User)
	return u
}

// rootRedirect sends everyone to the lists page, the app's only feature.
func (a *App) rootRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/lists", http.StatusSeeOther)
}

func (a *App) loginPage(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		if _, err := a.store.GetSessionUser(r.Context(), cookie.Value); err == nil {
			http.Redirect(w, r, "/lists", http.StatusSeeOther)
			return
		}
	}
	a.render(w, "login.html", a.authPage(""))
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	id, hash, err := a.store.GetUserCredentials(r.Context(), username)
	if err != nil || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		w.WriteHeader(http.StatusUnauthorized)
		a.render(w, "login.html", a.authPage("Invalid username or password."))
		return
	}
	a.startSession(w, r, id)
}

func (a *App) register(w http.ResponseWriter, r *http.Request) {
	// Check the code first so someone without it learns nothing else, such as
	// which usernames are taken.
	code := r.FormValue("code")
	if a.registrationCode != "" && subtle.ConstantTimeCompare([]byte(code), []byte(a.registrationCode)) != 1 {
		w.WriteHeader(http.StatusForbidden)
		a.render(w, "login.html", a.authPage("That registration code is not valid."))
		return
	}
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")

	if username == "" || len(username) > maxUsernameLen {
		w.WriteHeader(http.StatusBadRequest)
		a.render(w, "login.html", a.authPage("Username must be 1-50 characters."))
		return
	}
	if len(password) < 4 {
		w.WriteHeader(http.StatusBadRequest)
		a.render(w, "login.html", a.authPage("Password must be at least 4 characters."))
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
			a.render(w, "login.html", a.authPage("That username is already taken."))
			return
		}
		a.serverError(w, err)
		return
	}
	a.startSession(w, r, id)
}

func (a *App) startSession(w http.ResponseWriter, r *http.Request, userID int) {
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
	http.Redirect(w, r, "/lists", http.StatusSeeOther)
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

// --- pages ---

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

const (
	maxListNameLen  = 100
	maxFilmTitleLen = 200
	maxYearLen      = 20
	maxPosterLen    = 500
	maxUsernameLen  = 50
	maxImdbIDLen    = 20
	maxCommentLen   = 500
)

// --- lists ---

type listsData struct {
	UserID   int
	Username string
	Lists    []List
}

type listData struct {
	UserID      int
	Username    string
	List        List
	IsOwner     bool
	CanEdit     bool         // owner or editor: may add and remove titles
	Members     []ListMember // only loaded for the owner
	MemberError string
	Items       []ListItem
	PlexEnabled bool
	MissingOnly bool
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

// roleRank orders roles so a handler can ask for "at least editor".
var roleRank = map[string]int{roleViewer: 1, roleEditor: 2, roleOwner: 3}

// listAccess returns the user's role on the list: owner, their shared role, or
// viewer for a public list. Empty means no access.
func (a *App) listAccess(ctx context.Context, list List, userID int) (string, error) {
	if list.OwnerID == userID {
		return roleOwner, nil
	}
	role, err := a.store.ListMemberRole(ctx, list.ID, userID)
	if err != nil || role != "" {
		return role, err
	}
	if list.IsPublic {
		return roleViewer, nil
	}
	return "", nil
}

// loadList loads the list in the request path for a user who needs at least
// the given role. Lists the user can't see look exactly like missing ones (404);
// a user who can see the list but lacks the role gets 403. On success the
// returned list has Access set.
func (a *App) loadList(w http.ResponseWriter, r *http.Request, need string) (List, bool) {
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
	list.Access, err = a.listAccess(r.Context(), list, currentUser(r).ID)
	if err != nil {
		a.serverError(w, err)
		return List{}, false
	}
	if list.Access == "" {
		http.NotFound(w, r)
		return List{}, false
	}
	if roleRank[list.Access] < roleRank[need] {
		http.Error(w, "you don't have permission to change this list", http.StatusForbidden)
		return List{}, false
	}
	return list, true
}

// listPage shows a list to anyone who may view it, with each item's comments.
func (a *App) listPage(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleViewer)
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

	data := listData{}
	if a.plex != nil {
		inPlex, err := a.store.ListItemsInPlex(r.Context(), list.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
		data.PlexEnabled = true
		// "missing" shows only the items that aren't in the Plex library.
		missingOnly := r.URL.Query().Get("missing") == "1"
		kept := items[:0]
		for _, item := range items {
			item.InPlex = inPlex[item.ID]
			if missingOnly && item.InPlex {
				continue
			}
			kept = append(kept, item)
		}
		items = kept
		data.MissingOnly = missingOnly
	}

	user := currentUser(r)
	data.UserID = user.ID
	data.Username = user.Username
	data.List = list
	data.IsOwner = list.Access == roleOwner
	data.CanEdit = roleRank[list.Access] >= roleRank[roleEditor]
	data.MemberError = memberErrors[r.URL.Query().Get("member_error")]
	if data.IsOwner {
		data.Members, err = a.store.ListMembers(r.Context(), list.ID)
		if err != nil {
			a.serverError(w, err)
			return
		}
	}
	data.Items = items
	a.render(w, "list.html", data)
}

func (a *App) addListComment(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleViewer)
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

func (a *App) updateList(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleOwner)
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
	list, ok := a.loadList(w, r, roleOwner)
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

// listSearch renders OMDb matches for the list's add-a-movie box. Only people
// who can add titles get results.
func (a *App) listSearch(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleEditor)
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
	list, ok := a.loadList(w, r, roleEditor)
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
	list, ok := a.loadList(w, r, roleEditor)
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

// memberErrors maps the member_error codes the sharing handlers redirect with
// to messages, so the page never echoes request text.
var memberErrors = map[string]string{
	"unknown_user": "No one has that username.",
	"self":         "You already own this list.",
}

// setListMember shares the list with a user, or changes their role.
func (a *App) setListMember(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleOwner)
	if !ok {
		return
	}
	role := r.FormValue("role")
	if role != roleViewer && role != roleEditor {
		http.Error(w, "role must be viewer or editor", http.StatusBadRequest)
		return
	}
	back := fmt.Sprintf("/lists/%d", list.ID)
	userID, err := a.store.UserIDByUsername(r.Context(), strings.TrimSpace(r.FormValue("username")))
	if errors.Is(err, pgx.ErrNoRows) {
		http.Redirect(w, r, back+"?member_error=unknown_user", http.StatusSeeOther)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	if userID == list.OwnerID {
		http.Redirect(w, r, back+"?member_error=self", http.StatusSeeOther)
		return
	}
	if err := a.store.SetListMember(r.Context(), list.ID, userID, role); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// maxShareSuggestions caps the usernames offered while typing in the share box.
const maxShareSuggestions = 8

// listMemberCandidates renders username suggestions for the share box: users
// whose name starts with what the owner has typed so far.
func (a *App) listMemberCandidates(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleOwner)
	if !ok {
		return
	}
	prefix := strings.TrimSpace(r.FormValue("username"))
	if prefix == "" || len(prefix) > maxUsernameLen {
		a.render(w, "user-suggestions", []string(nil))
		return
	}
	usernames, err := a.store.SearchShareCandidates(r.Context(), list.ID, list.OwnerID, prefix, maxShareSuggestions)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "user-suggestions", usernames)
}

// removeListMember stops sharing the list with a user.
func (a *App) removeListMember(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleOwner)
	if !ok {
		return
	}
	userID, err := strconv.Atoi(r.PathValue("userID"))
	if err != nil {
		http.Error(w, "bad user id", http.StatusBadRequest)
		return
	}
	if err := a.store.RemoveListMember(r.Context(), list.ID, userID); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d", list.ID), http.StatusSeeOther)
}

// navData feeds the shared top navigation.
type navData struct {
	Active   string // "lists" or "plex"
	Username string
	Initial  string // first letter of the username, for the avatar
}

// newNav is exposed to templates as "nav".
func newNav(active, username string) navData {
	initial, _ := utf8.DecodeRuneInString(username)
	return navData{Active: active, Username: username, Initial: strings.ToUpper(string(initial))}
}

// --- plex ---

type plexData struct {
	Username   string
	Enabled    bool
	ReturnPath string // page to come back to after saving the library filter
	Libraries  []PlexLibrary
	Query      string
	Movies     []PlexMovie
	Shows      []PlexMovie
	Truncated  bool
	Limit      int
	HasSynced  bool
	LastSynced time.Time
}

// plexLibraryData loads the synced Plex library. It reads only the stored copy,
// so it doesn't depend on Plex being reachable. With browseAll false, an empty
// query loads nothing: search is for finding a title, and the gallery is the
// way to browse everything.
func (a *App) plexLibraryData(r *http.Request, browseAll bool) (plexData, error) {
	data := plexData{
		Username:   currentUser(r).Username,
		Enabled:    a.plex != nil,
		Query:      strings.TrimSpace(r.FormValue("q")),
		ReturnPath: "/plex",
	}
	if browseAll {
		data.ReturnPath = "/plex/gallery"
	}
	if !data.Enabled {
		return data, nil
	}
	if data.Query == "" && !browseAll {
		// Search without a query shows no results, but still needs the library
		// list so the exclusion checkboxes can be drawn.
		libraries, err := a.store.PlexLibraryNames(r.Context())
		if err != nil {
			return plexData{}, err
		}
		data.Libraries = libraries
		lastSynced, hasSynced, err := a.store.PlexLastSynced(r.Context())
		if err != nil {
			return plexData{}, err
		}
		data.HasSynced = hasSynced
		data.LastSynced = lastSynced
		return data, nil
	}
	lastSynced, hasSynced, err := a.store.PlexLastSynced(r.Context())
	if err != nil {
		return plexData{}, err
	}
	data.HasSynced = hasSynced
	data.LastSynced = lastSynced

	libraries, err := a.store.PlexLibraryNames(r.Context())
	if err != nil {
		return plexData{}, err
	}
	data.Libraries = libraries

	library, err := a.store.ListPlexLibrary(r.Context(), data.Query)
	if err != nil {
		return plexData{}, err
	}
	if len(library) > maxPlexLibraryResults {
		library = library[:maxPlexLibraryResults]
		data.Truncated = true
		data.Limit = maxPlexLibraryResults
	}
	for _, item := range mergeDuplicates(library) {
		if item.MediaType == mediaSeries {
			data.Shows = append(data.Shows, item)
		} else {
			data.Movies = append(data.Movies, item)
		}
	}
	return data, nil
}

// mergeDuplicates collapses copies of the same title into one entry that lists
// every library holding a copy. Copies match on IMDb id, or on title and year
// when there's no id. The first copy seen supplies the card's details.
func mergeDuplicates(items []PlexMovie) []PlexMovie {
	merged := make([]PlexMovie, 0, len(items))
	seen := make(map[string]int, len(items))
	for _, item := range items {
		key := strings.ToLower(item.MediaType + "|" + item.Title + "|" + item.Year)
		if item.IMDbID != "" {
			key = item.MediaType + "|imdb:" + item.IMDbID
		}
		i, ok := seen[key]
		if !ok {
			seen[key] = len(merged)
			item.Libraries = []string{item.Library}
			merged = append(merged, item)
			continue
		}
		merged[i].Libraries = append(merged[i].Libraries, item.Library)
	}
	return merged
}

// plexPage searches the Plex library by title.
func (a *App) plexPage(w http.ResponseWriter, r *http.Request) {
	data, err := a.plexLibraryData(r, false)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "plex.html", data)
}

// plexGallery browses the whole library as a grid of posters, optionally
// narrowed by title.
func (a *App) plexGallery(w http.ResponseWriter, r *http.Request) {
	data, err := a.plexLibraryData(r, true)
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "plex-gallery.html", data)
}

// plexLibraries saves which libraries are included in search and the gallery.
// The form lists the included ones; anything else seen in the last sync is
// excluded. Only names from the local database are accepted.
func (a *App) plexLibraries(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	libraries, err := a.store.PlexLibraryNames(r.Context())
	if err != nil {
		a.serverError(w, err)
		return
	}
	included := make(map[string]bool, len(r.PostForm["include"]))
	for _, name := range r.PostForm["include"] {
		included[name] = true
	}
	var excluded []string
	for _, l := range libraries {
		if !included[l.Name] {
			excluded = append(excluded, l.Name)
		}
	}
	if err := a.store.SetExcludedPlexLibraries(r.Context(), excluded); err != nil {
		a.serverError(w, err)
		return
	}
	// Only return to pages that show the library filter.
	back := r.PostFormValue("return")
	if back != "/plex/gallery" {
		back = "/plex"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// plexSync reads the Plex movie and show libraries and replaces the stored copy.
func (a *App) plexSync(w http.ResponseWriter, r *http.Request) {
	if a.plex == nil {
		http.Error(w, "Plex is not configured", http.StatusServiceUnavailable)
		return
	}
	start := time.Now()
	slog.Debug("plex sync started", "user", currentUser(r).Username)
	library, err := a.plex.ListLibrary(r.Context())
	if err != nil {
		a.serverError(w, err)
		return
	}
	slog.Debug("plex library fetched", "items", len(library), "elapsed", time.Since(start).Round(time.Millisecond))
	if err := a.store.ReplacePlexLibrary(r.Context(), library); err != nil {
		a.serverError(w, err)
		return
	}
	slog.Info("plex sync finished", "items", len(library), "duration", time.Since(start).Round(time.Millisecond))
	http.Redirect(w, r, "/plex", http.StatusSeeOther)
}

// plexThumb serves a synced movie's poster through the app, so the Plex token
// stays on the server. The path comes from our own database, never from the
// request.
func (a *App) plexThumb(w http.ResponseWriter, r *http.Request) {
	if a.plex == nil {
		http.NotFound(w, r)
		return
	}
	thumb, ok, err := a.store.PlexThumbPath(r.Context(), r.PathValue("ratingKey"))
	if err != nil {
		a.serverError(w, err)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	body, contentType, err := a.plex.Image(r.Context(), thumb)
	if err != nil {
		a.serverError(w, err)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	if _, err := io.Copy(w, body); err != nil {
		log.Printf("plex thumb copy %s: %v", thumb, err)
	}
}

// --- helpers ---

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
