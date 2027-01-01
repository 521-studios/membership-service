package api

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/521studios/membership-service/internal/store"
)

type gameSummary struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	AmGM       bool    `json:"am_gm"`
	GameSystem *string `json:"game_system"`
}

func summarize(g store.Game, sub string) gameSummary {
	return gameSummary{ID: g.ID, Name: g.Name, AmGM: g.GMSub == sub, GameSystem: g.GameSystem}
}

type characterOut struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	OwnerSub string `json:"owner_sub"`
	Username string `json:"username"`
	Position *int   `json:"position"`
}

// personOut is the GM or an owner. UserID is their number in Let's Roll, null
// if they have none.
type personOut struct {
	Sub      string `json:"sub"`
	Username string `json:"username"`
	UserID   *int64 `json:"user_id"`
}

type gameOut struct {
	gameSummary
	GMSub      string         `json:"gm_sub"`
	ArchivedAt *string        `json:"archived_at"`
	Version    int64          `json:"version"`
	Characters []characterOut `json:"characters"`
	People     []personOut    `json:"people"` // each once, the GM first
}

// listGames: GET /api/membership/games?on_behalf_of=<sub>, the person's
// unarchived games.
func (s *server) listGames(w http.ResponseWriter, r *http.Request) {
	client, ok := s.caller(w, r, scopeRead)
	if !ok {
		return
	}
	sub, ok := onBehalfOf(w, r)
	if !ok {
		return
	}
	log.Printf("read games: client=%s user=%s", client, sub)
	games, err := s.store.Games(r.Context(), sub)
	if err != nil {
		log.Printf("read games: user=%s: %v", sub, err)
		writeError(w, http.StatusInternalServerError, "store_error")
		return
	}
	out := make([]gameSummary, 0, len(games))
	for _, g := range games {
		out = append(out, summarize(g, sub))
	}
	writeJSON(w, http.StatusOK, out)
}

// getGame: GET /api/membership/games/{id}?on_behalf_of=<sub>. A person who
// isn't the GM and owns no character gets the same 404 as for a game that
// doesn't exist. Archived games still answer.
func (s *server) getGame(w http.ResponseWriter, r *http.Request) {
	client, ok := s.caller(w, r, scopeRead)
	if !ok {
		return
	}
	sub, ok := onBehalfOf(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	log.Printf("read game: client=%s user=%s game=%s", client, sub, id)
	g, found, err := s.store.Game(r.Context(), id)
	if err != nil {
		log.Printf("read game %s: %v", id, err)
		writeError(w, http.StatusInternalServerError, "store_error")
		return
	}
	if !found || !g.Member(sub) {
		writeError(w, http.StatusNotFound, "game_not_found")
		return
	}
	g.SortCharacters()
	subs := []string{g.GMSub}
	for _, c := range g.Characters {
		if !slices.Contains(subs, c.OwnerSub) {
			subs = append(subs, c.OwnerSub)
		}
	}
	people, err := s.store.Profiles(r.Context(), subs)
	if err != nil {
		log.Printf("read game %s profiles: %v", id, err)
		writeError(w, http.StatusInternalServerError, "store_error")
		return
	}
	out := gameOut{
		gameSummary: summarize(g, sub), GMSub: g.GMSub, ArchivedAt: g.ArchivedAt, Version: g.Version,
		Characters: make([]characterOut, 0, len(g.Characters)),
	}
	for _, p := range subs {
		out.People = append(out.People, personOut{Sub: p, Username: people[p].Username, UserID: people[p].UserID})
	}
	for _, c := range g.Characters {
		out.Characters = append(out.Characters, characterOut{ID: c.ID, Name: c.Name, OwnerSub: c.OwnerSub, Username: people[c.OwnerSub].Username, Position: c.Position})
	}
	writeJSON(w, http.StatusOK, out)
}

type profileIn struct {
	Sub      string `json:"sub"`
	Username string `json:"username"`
	UserID   *int64 `json:"user_id"`
}

type putBody struct {
	Name       string            `json:"name"`
	GMSub      string            `json:"gm_sub"`
	ArchivedAt *string           `json:"archived_at"`
	GameSystem *string           `json:"game_system"`
	Version    int64             `json:"version"`
	Characters []store.Character `json:"characters"`
	Profiles   []profileIn       `json:"profiles"`
}

// putGame: PUT /api/membership/games/{id}, Let's Roll replacing a game and
// the profiles of its GM and owners. Higher version replaces; equal is a
// repeat (200, nothing written); lower is a 409 with the stored version.
func (s *server) putGame(w http.ResponseWriter, r *http.Request) {
	client, ok := s.caller(w, r, scopeWrite)
	if !ok {
		return
	}
	id := r.PathValue("id")
	b, err := decodeBody(w, r)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			log.Printf("put game: client=%s game=%s refused: body over %d bytes", client, id, MaxBody)
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large")
			return
		}
		log.Printf("put game: client=%s game=%s refused: %v", client, id, err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "error_description": err.Error()})
		return
	}
	g := store.Game{ID: id, Name: b.Name, GMSub: b.GMSub, ArchivedAt: b.ArchivedAt, GameSystem: b.GameSystem, Version: b.Version, Characters: b.Characters}
	if msg := validate(g, b.Profiles); msg != "" {
		log.Printf("put game: client=%s game=%s refused: %s", client, id, msg)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_game", "error_description": msg})
		return
	}
	people := make([]store.Profile, 0, len(b.Profiles))
	for _, p := range b.Profiles {
		people = append(people, store.Profile{Sub: p.Sub, Username: p.Username, UserID: p.UserID})
	}
	written, err := s.store.Put(r.Context(), g, people)
	var stale *store.StaleError
	switch {
	case errors.As(err, &stale):
		log.Printf("put game: client=%s game=%s version=%d refused: stored %d", client, id, g.Version, stale.Stored)
		writeJSON(w, http.StatusConflict, map[string]any{"error": "stale_version", "stored_version": stale.Stored})
	case errors.Is(err, store.ErrTooManyItems):
		log.Printf("put game: client=%s game=%s version=%d refused: too many member changes", client, id, g.Version)
		writeError(w, http.StatusUnprocessableEntity, "too_many_member_changes")
	case err != nil:
		log.Printf("put game: client=%s game=%s version=%d: %v", client, id, g.Version, err)
		writeError(w, http.StatusInternalServerError, "store_error")
	default:
		log.Printf("put game: client=%s game=%s version=%d written=%t", client, id, g.Version, written)
		writeJSON(w, http.StatusOK, map[string]any{"version": g.Version, "written": written})
	}
}

// gameVersions: GET /api/membership/game-versions, every stored game and
// its version, for Let's Roll's prune after a restore (6gju.17). mem:write,
// so a reader can't list every game.
func (s *server) gameVersions(w http.ResponseWriter, r *http.Request) {
	client, ok := s.caller(w, r, scopeWrite)
	if !ok {
		return
	}
	games, err := s.store.Versions(r.Context())
	if err != nil {
		log.Printf("list versions: client=%s: %v", client, err)
		writeError(w, http.StatusInternalServerError, "store_error")
		return
	}
	log.Printf("list versions: client=%s games=%d", client, len(games))
	if games == nil {
		games = []store.GameVersion{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"games": games})
}

// deleteGame: DELETE /api/membership/games/{id}?version=V removes a game a
// restore lost (6gju.17), only if its stored version is still exactly V,
// the one game-versions listed. Anything else is a 409.
func (s *server) deleteGame(w http.ResponseWriter, r *http.Request) {
	client, ok := s.caller(w, r, scopeWrite)
	if !ok {
		return
	}
	id := r.PathValue("id")
	version, ok := versionParam(r)
	if !digits(id) || !ok {
		log.Printf("delete game: client=%s game=%s refused: bad id or version %q", client, id, r.URL.RawQuery)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request", "error_description": "an all-digit game id and exactly one positive version are required"})
		return
	}
	deleted, err := s.store.Delete(r.Context(), id, version)
	var stale *store.StaleError
	switch {
	case errors.As(err, &stale):
		log.Printf("delete game: client=%s game=%s version=%d refused: stored %d", client, id, version, stale.Stored)
		writeJSON(w, http.StatusConflict, map[string]any{"error": "stale_version", "stored_version": stale.Stored})
	case errors.Is(err, store.ErrTooManyItems):
		log.Printf("delete game: client=%s game=%s version=%d refused: too many members", client, id, version)
		writeError(w, http.StatusUnprocessableEntity, "too_many_member_changes")
	case err != nil:
		log.Printf("delete game: client=%s game=%s version=%d: %v", client, id, version, err)
		writeError(w, http.StatusInternalServerError, "store_error")
	default:
		log.Printf("delete game: client=%s game=%s version=%d deleted=%t", client, id, version, deleted)
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": deleted})
	}
}

// versionParam is the query's one positive version. A malformed query is
// refused, not read around (r.URL.Query() drops the bad pair).
func versionParam(r *http.Request) (int64, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["version"]) != 1 || !digits(q["version"][0]) {
		return 0, false
	}
	v, err := strconv.ParseInt(q["version"][0], 10, 64)
	return v, err == nil && v > 0
}

// decodeBody reads exactly one JSON value of at most MaxBody bytes.
func decodeBody(w http.ResponseWriter, r *http.Request) (putBody, error) {
	var b putBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBody))
	if err := dec.Decode(&b); err != nil {
		return b, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			err = errors.New("data after the JSON body")
		}
		return b, err
	}
	return b, nil
}

// validate returns why g can't be stored, or "". Names may be blank or long
// and positions null: Rails doesn't check them, and refusing would make that
// game impossible to change.
func validate(g store.Game, profiles []profileIn) string {
	switch {
	case !digits(g.ID):
		return "the game id must be all digits"
	case g.Version <= 0:
		return "version must be a positive integer"
	case blank(g.GMSub):
		return "gm_sub is required"
	}
	seen := map[string]bool{}
	members := map[string]bool{g.GMSub: true}
	for _, c := range g.Characters {
		switch {
		case blank(c.ID):
			return "every character needs an id"
		case seen[c.ID]:
			return "character id " + c.ID + " appears twice"
		case blank(c.OwnerSub):
			return "character " + c.ID + " has no owner_sub"
		}
		seen[c.ID] = true
		members[c.OwnerSub] = true
	}
	sent := map[string]bool{}
	for _, p := range profiles {
		switch {
		case !members[p.Sub]:
			return "profile " + p.Sub + " is neither the GM nor an owner"
		case sent[p.Sub]:
			return "profile " + p.Sub + " appears twice"
		}
		sent[p.Sub] = true
	}
	for sub := range members {
		if !sent[sub] {
			return "no profile for " + sub
		}
	}
	return ""
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }

func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
