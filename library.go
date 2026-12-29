package main

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	maxLibraryNameLen = 50
	// maxCSVBytes comfortably holds maxCSVRows rows of title, year and id.
	maxCSVBytes = 1 << 20
	maxCSVRows  = 5000
	// maxCopyBytes bounds the copy form: maxLibraryResults ticked ids fit
	// many times over.
	maxCopyBytes = 1 << 18
	// missingAny is the list filter for titles in no library.
	missingAny = "any"
)

// filterByLibrary records which libraries hold each item, and drops the items
// the missing filter hides.
func filterByLibrary(items []ListItem, inLibraries map[int][]string, missing, missingName string) []ListItem {
	kept := items[:0]
	for _, item := range items {
		item.InLibraries = inLibraries[item.ID]
		if missing == missingAny && len(item.InLibraries) > 0 {
			continue
		}
		if missingName != "" && slices.Contains(item.InLibraries, missingName) {
			continue
		}
		kept = append(kept, item)
	}
	return kept
}

// addTitleData feeds the "add-title" template.
type addTitleData struct {
	Base    string // path that serves the /search and /items routes
	Heading string
	CSV     bool // offer a CSV upload, which only libraries support
}

// newAddTitle is exposed to templates as "addTitle".
func newAddTitle(base, heading string, csv bool) addTitleData {
	return addTitleData{Base: base, Heading: heading, CSV: csv}
}

// removeItemData feeds the "remove-item" template.
type removeItemData struct {
	LibraryID int
	ItemID    int
	Title     string
}

// newRemoveItem is exposed to templates as "removeItem".
func newRemoveItem(libraryID, itemID int, title string) removeItemData {
	return removeItemData{LibraryID: libraryID, ItemID: itemID, Title: title}
}

type librariesData struct {
	Username  string
	Libraries []Library
}

// libraryData is shared by every page of one library.
type libraryData struct {
	Username  string
	Library   Library
	CanSync   bool
	CanDelete bool
	Notice    string

	Sections  []LibrarySection
	Query     string
	Show      string // mediaMovie, mediaSeries, or empty for both
	Movies    []LibraryItem
	Shows     []LibraryItem
	Truncated bool
	Limit     int

	// CopyTargets are the libraries these titles can be copied into.
	CopyTargets []Library
}

func (a *App) librariesPage(w http.ResponseWriter, r *http.Request) {
	libraries, err := a.store.Libraries(r.Context())
	if err != nil {
		a.serverError(w, err)
		return
	}
	a.render(w, "libraries.html", librariesData{Username: currentUser(r).Username, Libraries: libraries})
}

func (a *App) createLibrary(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > maxLibraryNameLen {
		http.Error(w, "library name must be 1-50 characters", http.StatusBadRequest)
		return
	}
	// Reserved so that setting up Plex later can't collide with a custom library.
	if strings.EqualFold(name, plexLibraryName) {
		http.Error(w, "that name is reserved for the synced Plex library", http.StatusUnprocessableEntity)
		return
	}
	id, err := a.store.CreateCustomLibrary(r.Context(), name, currentUser(r).ID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		http.Error(w, "a library with that name already exists", http.StatusConflict)
		return
	}
	if err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/libraries/%d", id), http.StatusSeeOther)
}

// loadLibrary loads the library in the request path.
func (a *App) loadLibrary(w http.ResponseWriter, r *http.Request) (Library, bool) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		http.Error(w, "bad library id", http.StatusBadRequest)
		return Library{}, false
	}
	library, err := a.store.GetLibrary(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return Library{}, false
	}
	if err != nil {
		a.serverError(w, err)
		return Library{}, false
	}
	return library, true
}

// loadCustomLibrary is loadLibrary for changes made by hand, which a synced
// library would lose at its next sync.
func (a *App) loadCustomLibrary(w http.ResponseWriter, r *http.Request) (Library, bool) {
	library, ok := a.loadLibrary(w, r)
	if ok && !library.Custom() {
		http.Error(w, "this library is filled by syncing", http.StatusUnprocessableEntity)
		return Library{}, false
	}
	return library, ok
}

// canDelete reports whether the user may delete the library: only custom ones,
// by their creator, or by anyone once the creator's account is gone.
func canDelete(library Library, userID int) bool {
	return library.Custom() && (library.CreatedBy == userID || library.CreatedBy == 0)
}

func (a *App) newLibraryData(r *http.Request, library Library) libraryData {
	user := currentUser(r)
	return libraryData{
		Username:  user.Username,
		Library:   library,
		CanSync:   library.Kind == libraryPlex && a.plex != nil,
		CanDelete: canDelete(library, user.ID),
	}
}

// libraryPage browses a library as a grid of posters, optionally narrowed by
// title. It reads only stored items, so it doesn't depend on a synced server
// being reachable.
func (a *App) libraryPage(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadLibrary(w, r)
	if !ok {
		return
	}
	show := r.FormValue("show")
	if show != "" && show != mediaMovie && show != mediaSeries {
		http.Error(w, "show must be movie or series", http.StatusBadRequest)
		return
	}
	data := a.newLibraryData(r, library)
	data.Show = show
	data.Notice = addedNotice(r)
	data.Query = strings.TrimSpace(r.FormValue("q"))
	sections, err := a.store.LibrarySections(r.Context(), library.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	data.Sections = sections
	libraries, err := a.store.Libraries(r.Context())
	if err != nil {
		a.serverError(w, err)
		return
	}
	data.CopyTargets = copyTargets(libraries, library.ID)
	if notice := copiedNotice(r, data.CopyTargets); notice != "" {
		data.Notice = notice
	}
	items, err := a.store.LibraryItems(r.Context(), library.ID, data.Query, data.Show)
	if err != nil {
		a.serverError(w, err)
		return
	}
	if len(items) > maxLibraryResults {
		items = items[:maxLibraryResults]
		data.Truncated, data.Limit = true, maxLibraryResults
	}
	for _, item := range mergeDuplicates(items) {
		if item.MediaType == mediaSeries {
			data.Shows = append(data.Shows, item)
			continue
		}
		data.Movies = append(data.Movies, item)
	}
	a.render(w, "library.html", data)
}

// mergeDuplicates collapses copies of the same title into one entry that lists
// every section holding a copy. Copies match on IMDb id, or on title and year
// when there's no id. The first copy seen supplies the card's details.
func mergeDuplicates(items []LibraryItem) []LibraryItem {
	merged := make([]LibraryItem, 0, len(items))
	seen := make(map[string]int, len(items))
	for _, item := range items {
		key := strings.ToLower(item.MediaType + "|" + item.Title + "|" + item.Year)
		if item.IMDbID != "" {
			key = item.MediaType + "|imdb:" + item.IMDbID
		}
		i, ok := seen[key]
		if !ok {
			seen[key] = len(merged)
			if item.Section != "" {
				item.Sections = []string{item.Section}
			}
			merged = append(merged, item)
			continue
		}
		if item.Section != "" {
			merged[i].Sections = append(merged[i].Sections, item.Section)
		}
	}
	return merged
}

func (a *App) deleteLibrary(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadCustomLibrary(w, r)
	if !ok {
		return
	}
	if !canDelete(library, currentUser(r).ID) {
		http.Error(w, "only the person who created this library can delete it", http.StatusForbidden)
		return
	}
	if err := a.store.DeleteLibrary(r.Context(), library.ID); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, "/libraries", http.StatusSeeOther)
}

// syncLibrary reads a synced library from its server and replaces the stored copy.
func (a *App) syncLibrary(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadLibrary(w, r)
	if !ok {
		return
	}
	if library.Kind != libraryPlex {
		http.Error(w, "this library can't be synced", http.StatusUnprocessableEntity)
		return
	}
	if a.plex == nil {
		http.Error(w, "Plex is not configured", http.StatusServiceUnavailable)
		return
	}
	start := time.Now()
	slog.Debug("plex sync started", "user", currentUser(r).Username)
	items, err := a.plex.ListLibrary(r.Context())
	if err != nil {
		a.serverError(w, err)
		return
	}
	slog.Debug("plex library fetched", "items", len(items), "elapsed", time.Since(start).Round(time.Millisecond))
	if err := a.store.ReplaceLibraryItems(r.Context(), library.ID, items); err != nil {
		a.serverError(w, err)
		return
	}
	slog.Info("plex sync finished", "items", len(items), "duration", time.Since(start).Round(time.Millisecond))
	http.Redirect(w, r, fmt.Sprintf("/libraries/%d", library.ID), http.StatusSeeOther)
}

// setLibrarySections saves which sections are included. The form lists the
// included ones; anything else seen in the last sync is excluded. Only names
// from the database are accepted.
func (a *App) setLibrarySections(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadLibrary(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	sections, err := a.store.LibrarySections(r.Context(), library.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	var excluded []string
	for _, s := range sections {
		if !slices.Contains(r.PostForm["include"], s.Name) {
			excluded = append(excluded, s.Name)
		}
	}
	if err := a.store.SetExcludedSections(r.Context(), library.ID, excluded); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/libraries/%d", library.ID), http.StatusSeeOther)
}

// addedNotice describes the result of the last add, from the counts in the
// redirect URL, so the page never echoes request text.
func addedNotice(r *http.Request) string {
	added, addedErr := strconv.Atoi(r.URL.Query().Get("added"))
	skipped, skippedErr := strconv.Atoi(r.URL.Query().Get("skipped"))
	if addedErr != nil || skippedErr != nil {
		return ""
	}
	return fmt.Sprintf("Added %d, skipped %d already in this library.", added, skipped)
}

func (a *App) librarySearch(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadCustomLibrary(w, r)
	if !ok {
		return
	}
	form, err := parseTitleSearch(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a.render(w, "title-search-results", a.titleSearch(r.Context(), fmt.Sprintf("/libraries/%d", library.ID), form))
}

func (a *App) addLibraryItem(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadCustomLibrary(w, r)
	if !ok {
		return
	}
	form, err := parseTitleForm(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	details := a.lookupTitleDetails(r.Context(), form.MediaType, form.ImdbID, form.Title)
	imdbID := form.ImdbID
	if imdbID == "" {
		imdbID = details.ImdbID
	}
	added, err := a.store.AddLibraryItems(r.Context(), library.ID, []LibraryItem{{
		MediaType: form.MediaType, Title: form.Title, Year: form.Year, Poster: form.Poster, IMDbID: imdbID,
		ContentRating: details.Rated, Rating: details.ImdbRating, Runtime: details.Runtime,
		Genres: details.Genre, Director: details.Director, Summary: details.Plot,
	}})
	if err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/libraries/%d?added=%d&skipped=%d", library.ID, added, 1-added), http.StatusSeeOther)
}

func (a *App) deleteLibraryItem(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadCustomLibrary(w, r)
	if !ok {
		return
	}
	itemID, err := strconv.Atoi(r.PathValue("itemID"))
	if err != nil {
		http.Error(w, "bad item id", http.StatusBadRequest)
		return
	}
	if err := a.store.DeleteLibraryItem(r.Context(), library.ID, itemID); err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/libraries/%d", library.ID), http.StatusSeeOther)
}

// csvTypes maps the accepted values of a CSV "type" column to media types.
var csvTypes = map[string]string{
	"": mediaMovie, "movie": mediaMovie,
	"series": mediaSeries, "tv": mediaSeries, "tv show": mediaSeries, "show": mediaSeries,
}

// parseTitlesCSV reads titles from a CSV with a header row. The "title" column
// is required; "year", "type" and "imdb_id" are optional, and other columns are
// ignored. Any bad row rejects the whole file.
func parseTitlesCSV(r io.Reader) ([]LibraryItem, error) {
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = -1 // short rows just leave optional columns empty

	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("unable to read the header row: %w", err)
	}
	columns := make(map[string]int, len(header))
	for i, name := range header {
		// Excel starts UTF-8 files with a byte order mark.
		name = strings.TrimPrefix(name, "\ufeff")
		columns[strings.ToLower(strings.TrimSpace(name))] = i
	}
	if _, ok := columns["title"]; !ok {
		return nil, errors.New(`the header row needs a "title" column`)
	}

	var items []LibraryItem
	for row := 2; ; row++ {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return items, nil
		}
		if err != nil {
			return nil, fmt.Errorf("unable to read row %d: %w", row, err)
		}
		field := func(name string) string {
			i, ok := columns[name]
			if !ok || i >= len(record) {
				return ""
			}
			return strings.TrimSpace(record[i])
		}
		item := LibraryItem{Title: field("title"), Year: field("year"), IMDbID: field("imdb_id")}
		if item.Title == "" {
			continue
		}
		mediaType, ok := csvTypes[strings.ToLower(field("type"))]
		if !ok {
			return nil, fmt.Errorf("row %d: type must be movie or tv", row)
		}
		item.MediaType = mediaType
		if len(item.Title) > maxFilmTitleLen || len(item.Year) > maxYearLen || len(item.IMDbID) > maxImdbIDLen {
			return nil, fmt.Errorf("row %d: title, year or imdb_id is too long", row)
		}
		if len(items) == maxCSVRows {
			return nil, fmt.Errorf("the file has more than %d titles", maxCSVRows)
		}
		items = append(items, item)
	}
}

// importLibraryCSV adds the titles in an uploaded CSV. It makes no OMDb calls,
// so a large file can't use up the API allowance.
func (a *App) importLibraryCSV(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadCustomLibrary(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCSVBytes)
	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "choose a CSV file of at most 1 MiB", http.StatusBadRequest)
		return
	}
	defer file.Close()

	items, err := parseTitlesCSV(file)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	added, err := a.store.AddLibraryItems(r.Context(), library.ID, items)
	if err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/libraries/%d?added=%d&skipped=%d", library.ID, added, len(items)-added), http.StatusSeeOther)
}

// copyTargets returns the libraries that titles from fromID can be copied into.
func copyTargets(libraries []Library, fromID int) []Library {
	targets := make([]Library, 0, len(libraries))
	for _, l := range libraries {
		if l.Custom() && l.ID != fromID {
			targets = append(targets, l)
		}
	}
	return targets
}

// copiedNotice describes the result of the last copy, or is empty. The library
// name comes from targets, so the page never echoes request text.
func copiedNotice(r *http.Request, targets []Library) string {
	query := r.URL.Query()
	copied, copiedErr := strconv.Atoi(query.Get("copied"))
	skipped, skippedErr := strconv.Atoi(query.Get("skipped"))
	if copiedErr != nil || skippedErr != nil {
		return ""
	}
	for _, target := range targets {
		if query.Get("to") == strconv.Itoa(target.ID) {
			return fmt.Sprintf("Copied %d to %s, skipped %d already there.", copied, target.Name, skipped)
		}
	}
	return ""
}

// loadCopyTarget loads the library titles are being copied into, which must be
// a custom one.
func (a *App) loadCopyTarget(w http.ResponseWriter, r *http.Request, id int) (Library, bool) {
	target, err := a.store.GetLibrary(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return Library{}, false
	}
	if err != nil {
		a.serverError(w, err)
		return Library{}, false
	}
	if !target.Custom() {
		http.Error(w, "titles can't be copied into a synced library", http.StatusUnprocessableEntity)
		return Library{}, false
	}
	return target, true
}

// copyList copies every title on a list into a custom library. It takes an
// editor, since libraries are visible to everyone and the list may not be.
func (a *App) copyList(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleEditor)
	if !ok {
		return
	}
	toID, err := strconv.ParseInt(r.PostFormValue("to"), 10, 32)
	if err != nil {
		http.Error(w, "bad destination library", http.StatusBadRequest)
		return
	}
	target, ok := a.loadCopyTarget(w, r, int(toID))
	if !ok {
		return
	}
	copied, skipped, err := a.store.CopyListToLibrary(r.Context(), list.ID, target.ID)
	if err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/lists/%d?to=%d&copied=%d&skipped=%d", list.ID, target.ID, copied, skipped), http.StatusSeeOther)
}

// copyLibraryItems copies the ticked titles of this library into a custom one.
func (a *App) copyLibraryItems(w http.ResponseWriter, r *http.Request) {
	library, ok := a.loadLibrary(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCopyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	toID, err := strconv.ParseInt(r.PostFormValue("to"), 10, 32)
	if err != nil || int(toID) == library.ID {
		http.Error(w, "bad destination library", http.StatusBadRequest)
		return
	}
	values := r.PostForm["item"]
	if len(values) == 0 || len(values) > maxLibraryResults {
		http.Error(w, fmt.Sprintf("choose between 1 and %d titles", maxLibraryResults), http.StatusBadRequest)
		return
	}
	itemIDs := make([]int, 0, len(values))
	for _, value := range values {
		id, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			http.Error(w, "bad item id", http.StatusBadRequest)
			return
		}
		itemIDs = append(itemIDs, int(id))
	}
	target, ok := a.loadCopyTarget(w, r, int(toID))
	if !ok {
		return
	}
	copied, err := a.store.CopyLibraryItems(r.Context(), library.ID, target.ID, itemIDs)
	if err != nil {
		a.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/libraries/%d?to=%d&copied=%d&skipped=%d",
		library.ID, target.ID, copied, len(itemIDs)-copied), http.StatusSeeOther)
}
