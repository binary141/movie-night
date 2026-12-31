package main

import (
	"context"
	"embed"
	"html/template"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// version is shown in every page's footer. Release builds set it with
// -ldflags "-X main.version=...".
var version = "dev"

func main() {
	loadDotEnv(".env")
	setupLogging(os.Getenv("LOG_LEVEL"))

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://movienight:movienight@localhost:5432/movienight?sslmode=disable"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "3411"
	}

	tmpl := parseTemplates()

	pool := mustConnect(dbURL)
	defer pool.Close()

	omdb := NewOMDB(os.Getenv("OMDB_API_KEY"))
	if omdb == nil {
		log.Print("OMDB_API_KEY not set — movie search disabled, manual titles still work")
	}

	plex := NewPlex(os.Getenv("PLEX_URL"), os.Getenv("PLEX_TOKEN"))
	if plex == nil {
		log.Print("PLEX_URL or PLEX_TOKEN not set — Plex syncing is off")
	}

	store := &Store{pool: pool}
	if plex != nil {
		if err := store.EnsurePlexLibrary(context.Background()); err != nil {
			log.Fatalf("unable to create the Plex library: %v", err)
		}
	}

	registrationCode := os.Getenv("REGISTRATION_CODE")
	if registrationCode == "" {
		log.Print("REGISTRATION_CODE not set — anyone who can reach the app can create an account")
	}

	app := &App{store: store, tmpl: tmpl, omdb: omdb, plex: plex, registrationCode: registrationCode}

	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		log.Fatal(err)
	}
	staticServer := http.FileServerFS(static)

	mux := http.NewServeMux()
	for _, path := range []string{
		"/favicon.ico", "/favicon-16x16.png", "/favicon-32x32.png",
		"/apple-touch-icon.png", "/android-chrome-192x192.png", "/android-chrome-512x512.png",
		"/site.webmanifest",
	} {
		mux.Handle("GET "+path, staticServer)
	}
	mux.HandleFunc("GET /login", app.loginPage)
	mux.HandleFunc("POST /login", app.login)
	mux.HandleFunc("POST /register", app.register)
	mux.HandleFunc("POST /logout", app.logout)
	mux.Handle("GET /{$}", app.requireUser(app.rootRedirect))
	mux.Handle("GET /libraries", app.requireUser(app.librariesPage))
	mux.Handle("POST /libraries", app.requireUser(app.createLibrary))
	mux.Handle("GET /libraries/{id}", app.requireUser(app.libraryPage))
	mux.Handle("POST /libraries/{id}/delete", app.requireUser(app.deleteLibrary))
	mux.Handle("POST /libraries/{id}/sync", app.requireUser(app.syncLibrary))
	mux.Handle("POST /libraries/{id}/sections", app.requireUser(app.setLibrarySections))
	mux.Handle("GET /libraries/{id}/search", app.requireUser(app.librarySearch))
	mux.Handle("POST /libraries/{id}/items", app.requireUser(app.addLibraryItem))
	mux.Handle("POST /libraries/{id}/items/{itemID}/delete", app.requireUser(app.deleteLibraryItem))
	mux.Handle("POST /libraries/{id}/csv", app.requireUser(app.importLibraryCSV))
	mux.Handle("POST /libraries/{id}/copy", app.requireUser(app.copyLibraryItems))
	mux.Handle("GET /plex/thumb/{ratingKey}", app.requireUser(app.plexThumb))
	mux.Handle("GET /lists", app.requireUser(app.listsPage))
	mux.Handle("POST /lists", app.requireUser(app.createList))
	mux.Handle("GET /lists/{id}", app.requireUser(app.listPage))
	mux.Handle("POST /lists/{id}/update", app.requireUser(app.updateList))
	mux.Handle("POST /lists/{id}/delete", app.requireUser(app.deleteList))
	mux.Handle("GET /lists/{id}/member-candidates", app.requireUser(app.listMemberCandidates))
	mux.Handle("POST /lists/{id}/members", app.requireUser(app.setListMember))
	mux.Handle("POST /lists/{id}/members/{userID}/delete", app.requireUser(app.removeListMember))
	mux.Handle("POST /lists/{id}/items/{itemID}/reactions", app.requireUser(app.toggleReaction))
	mux.Handle("POST /lists/{id}/copy", app.requireUser(app.copyList))
	mux.Handle("GET /lists/{id}/search", app.requireUser(app.listSearch))
	mux.Handle("POST /lists/{id}/items", app.requireUser(app.addListItem))
	mux.Handle("POST /lists/{id}/items/{itemID}/delete", app.requireUser(app.deleteListItem))
	mux.Handle("POST /lists/{id}/items/{itemID}/comments", app.requireUser(app.addListComment))
	mux.Handle("POST /lists/{id}/comments/{commentID}/update", app.requireUser(app.updateListComment))
	mux.Handle("POST /lists/{id}/comments/{commentID}/delete", app.requireUser(app.deleteListComment))

	log.Printf("movie-night listening on :%s", port)
	log.Fatal(http.ListenAndServe(":"+port, mux))
}

// parseTemplates loads the embedded templates and the functions they use.
func parseTemplates() *template.Template {
	funcs := template.FuncMap{"nav": newNav, "addTitle": newAddTitle, "removeItem": newRemoveItem,
		"version": func() string { return version }}
	return template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html"))
}

// loadDotEnv reads KEY=VALUE lines from a .env file into the environment.
// Real environment variables take precedence; a missing file is fine.
func loadDotEnv(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if os.Getenv(key) == "" {
			os.Setenv(key, value)
		}
	}
}

// mustConnect retries so the app can come up alongside postgres in compose.
func mustConnect(url string) *pgxpool.Pool {
	var pool *pgxpool.Pool
	var err error
	for i := 0; i < 30; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		pool, err = pgxpool.New(ctx, url)
		if err == nil {
			err = pool.Ping(ctx)
		}
		if err == nil {
			err = migrate(ctx, pool)
		}
		cancel()
		if err == nil {
			return pool
		}
		if pool != nil {
			pool.Close()
		}
		log.Printf("waiting for database: %v", err)
		time.Sleep(time.Second)
	}
	log.Fatalf("could not connect to database: %v", err)
	return nil
}

// setupLogging makes slog the default logger at the given level (debug, info,
// warn or error; empty means info). The standard log package is routed through
// it too, so existing log.Printf calls appear as info.
func setupLogging(levelName string) {
	var level slog.Level
	var badLevel bool
	if levelName != "" && level.UnmarshalText([]byte(levelName)) != nil {
		level, badLevel = slog.LevelInfo, true
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	if badLevel {
		slog.Warn("unknown LOG_LEVEL, using info", "value", levelName)
	}
}
