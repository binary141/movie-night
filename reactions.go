package main

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// reactionKinds are the reactions a title on a list can get, in the order shown. Key is
// what's stored and submitted.
var reactionKinds = []struct{ Key, Emoji, Label string }{
	{Key: "like", Emoji: "👍", Label: "Thumbs up"},
	{Key: "love", Emoji: "❤️", Label: "Heart"},
}

// Reaction is one person's reaction to a title on a list.
type Reaction struct {
	ItemID   int
	Kind     string
	UserID   int
	Username string
}

// reactionButton is one kind of reaction and who has given it.
type reactionButton struct {
	Key   string
	Emoji string
	Label string
	Count int
	Users string // comma-separated usernames, shown on hover
	Mine  bool   // the current user gave this one
}

// reactionsData feeds the "reactions" template.
type reactionsData struct {
	ListID  int
	ItemID  int
	Buttons []reactionButton // every kind, including ones nobody has given
}

// newReactionsData tallies one title's reactions as userID sees them, ignoring
// those on other titles.
func newReactionsData(listID, itemID, userID int, reactions []Reaction) reactionsData {
	data := reactionsData{ListID: listID, ItemID: itemID, Buttons: make([]reactionButton, 0, len(reactionKinds))}
	for _, kind := range reactionKinds {
		button := reactionButton{Key: kind.Key, Emoji: kind.Emoji, Label: kind.Label}
		var users []string
		for _, r := range reactions {
			if r.ItemID != itemID || r.Kind != kind.Key {
				continue
			}
			users = append(users, r.Username)
			button.Mine = button.Mine || r.UserID == userID
		}
		button.Count, button.Users = len(users), strings.Join(users, ", ")
		data.Buttons = append(data.Buttons, button)
	}
	return data
}

// ListReactions returns the reactions to every title on the list, oldest first.
func (s *Store) ListReactions(ctx context.Context, listID int) ([]Reaction, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT r.list_item_id, r.reaction, r.user_id, u.username FROM list_item_reactions r
		 JOIN list_items i ON i.id = r.list_item_id
		 JOIN users u ON u.id = r.user_id
		 WHERE i.list_id = $1
		 ORDER BY r.created_at, r.user_id`, listID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Reaction])
}

// ToggleReaction removes the user's reaction of this kind from a title, or adds
// it if they hadn't given it. It reports false when the title isn't on this list.
func (s *Store) ToggleReaction(ctx context.Context, listID, itemID, userID int, kind string) (bool, error) {
	var onList bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM list_items WHERE id = $1 AND list_id = $2)`, itemID, listID).Scan(&onList)
	if err != nil || !onList {
		return false, err
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM list_item_reactions WHERE list_item_id = $1 AND user_id = $2 AND reaction = $3`,
		itemID, userID, kind)
	if err != nil || tag.RowsAffected() > 0 {
		return true, err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO list_item_reactions (list_item_id, user_id, reaction) VALUES ($1, $2, $3)
		 ON CONFLICT DO NOTHING`,
		itemID, userID, kind)
	return true, err
}

// toggleReaction lets anyone who can see a list react to its titles, and renders
// the title's updated reactions.
func (a *App) toggleReaction(w http.ResponseWriter, r *http.Request) {
	list, ok := a.loadList(w, r, roleViewer)
	if !ok {
		return
	}
	itemID, err := strconv.ParseInt(r.PathValue("itemID"), 10, 32)
	if err != nil {
		http.Error(w, "bad item id", http.StatusBadRequest)
		return
	}
	kind := r.PostFormValue("reaction")
	if !slices.ContainsFunc(reactionKinds, func(k struct{ Key, Emoji, Label string }) bool { return k.Key == kind }) {
		http.Error(w, "unknown reaction", http.StatusBadRequest)
		return
	}
	userID := currentUser(r).ID
	found, err := a.store.ToggleReaction(r.Context(), list.ID, int(itemID), userID, kind)
	if err != nil {
		a.serverError(w, fmt.Errorf("unable to toggle '%s' on item %d: %w", kind, itemID, err))
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	reactions, err := a.store.ListReactions(r.Context(), list.ID)
	if err != nil {
		a.serverError(w, fmt.Errorf("unable to load reactions for list %d: %w", list.ID, err))
		return
	}
	a.render(w, "reactions", newReactionsData(list.ID, int(itemID), userID, reactions))
}
