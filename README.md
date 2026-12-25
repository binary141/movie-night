# movie-night

A place for friends to keep lists of movies and TV shows, and comment on them.

Built with Go + Postgres on the backend and [htmx](https://htmx.org) on the front end.

## Running

```sh
cp .env.example .env   # add your OMDb API key (https://www.omdbapi.com/apikey.aspx)
docker compose --profile prod up --build
```

Then open http://localhost:3411, create an account, and start a list.
Searching OMDb (for titles, posters and details) needs the API key. Without it,
you can still add titles as typed.

## How it works

- **Accounts** — username/password (bcrypt-hashed) with cookie sessions stored
  in Postgres.
- **Lists** — create named lists. A list is private by default; tick *Public*
  and every signed-in user can see it. Only the owner can rename it, change its
  visibility, add or remove movies, or delete it.
- **Adding movies** — search OMDb for a movie or TV show, page through the
  results by scrolling, and add one. Its rating, runtime, genre, director and
  plot are copied from OMDb at that point. Searches and details are cached in
  Postgres, so repeats don't spend API credits.
- **Comments** — anyone who can see a list can comment on its movies. Authors
  can edit or delete their own comments.

## Development

Run Postgres via compose and the app locally:

```sh
docker compose up -d db
DATABASE_URL="postgres://movienight:movienight@localhost:5432/movienight?sslmode=disable" go run .
```

The schema is applied automatically on startup. Tables from the earlier
theater/voting version are no longer used, and can be dropped by hand.
