// Package api is the membership service's HTTP surface under
// /api/membership (521-architect membership-service.md, stage 1). Every
// caller is a 521 backend with a service token: Let's Roll writes its games
// (mem:write); Encounter Builder and Party Treasure read them (mem:read) on
// behalf of a user they have already signed in.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/521studios/membership-service/internal/auth"
	"github.com/521studios/membership-service/internal/store"
)

// OriginVerifyHeader carries the shared secret CloudFront adds to every
// origin request. The Function URL is auth NONE, so a request without it
// didn't come through CloudFront and gets a 403.
const OriginVerifyHeader = "X-Origin-Verify"

// MaxBody caps a PUT (architect, 2026-12-27): 413 above it.
const MaxBody = 256 << 10

const (
	scopeRead  = "mem:read"
	scopeWrite = "mem:write"
)

// Store is what the handlers need from store.Store.
type Store interface {
	Game(ctx context.Context, id string) (store.Game, bool, error)
	Games(ctx context.Context, sub string) ([]store.Game, error)
	Profiles(ctx context.Context, subs []string) (map[string]store.Profile, error)
	Put(ctx context.Context, g store.Game, people []store.Profile) (bool, error)
	Versions(ctx context.Context) ([]store.GameVersion, error)
	Delete(ctx context.Context, id string, version int64) (bool, error)
}

type server struct {
	client func(*http.Request, string) (string, error) // auth.Services.Client
	store  Store
}

// New returns the deployed handler behind the origin gate. originVerify
// holds every accepted value: the secret's AWSCURRENT and, during a
// rotation, its AWSPREVIOUS. Empty values are ignored; at least one must be
// set.
func New(originVerify []string, svc auth.Services, st Store) (http.Handler, error) {
	var accepted [][]byte
	for _, v := range originVerify {
		if v = strings.TrimSpace(v); v != "" {
			accepted = append(accepted, []byte(v))
		}
	}
	if len(accepted) == 0 {
		return nil, errors.New("origin-verify secret is empty")
	}
	return noStore(requireOrigin(accepted, (&server{client: svc.Client, store: st}).routes())), nil
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/membership/games", s.listGames)
	mux.HandleFunc("GET /api/membership/games/{id}", s.getGame)
	mux.HandleFunc("PUT /api/membership/games/{id}", s.putGame)
	mux.HandleFunc("DELETE /api/membership/games/{id}", s.deleteGame)
	mux.HandleFunc("GET /api/membership/game-versions", s.gameVersions)
	mux.HandleFunc("GET /api/membership/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}

// noStore marks every answer uncacheable, the 403s and 404s included:
// CloudFront can cache a 404 without the query string in its key, which
// would hand one person's "not in this game" to someone else.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// requireOrigin runs before routing, with a constant-time compare against
// every accepted value so timing doesn't tell which one matched.
func requireOrigin(accepted [][]byte, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := []byte(r.Header.Get(OriginVerifyHeader)), 0
		for _, want := range accepted {
			ok |= subtle.ConstantTimeCompare(got, want)
		}
		if ok != 1 {
			// A wrong value, not a missing one, means CloudFront and the secret
			// disagree (a rotation gone wrong). Never log the value.
			if len(got) > 0 {
				log.Printf("origin gate: X-Origin-Verify did not match (%q)", r.URL.Path)
			}
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// caller checks the service token for scope, or writes the refusal: 401 for
// a bad token, 403 for a missing scope, 500 if the issuer's keys couldn't be
// fetched. Never 502/503/504: lets-roll's CloudFront swaps those for its
// HTML maintenance page.
func (s *server) caller(w http.ResponseWriter, r *http.Request, scope string) (string, bool) {
	client, err := s.client(r, scope)
	var se *auth.ScopeError
	switch {
	case err == nil:
		return client, true
	case errors.Is(err, auth.ErrUnavailable):
		log.Printf("auth: %v", err)
		writeError(w, http.StatusInternalServerError, "auth_unavailable")
	case errors.As(err, &se):
		log.Printf("auth: %v", err)
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+se.Scope+`"`)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "insufficient_scope", "scope": se.Scope})
	default:
		log.Printf("auth: %v", err)
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token", "error_description": strings.TrimPrefix(err.Error(), "unauthorized: ")})
	}
	return "", false
}

// onBehalfOf is the user a read is for: exactly one non-empty value, never
// the token's own sub.
func onBehalfOf(w http.ResponseWriter, r *http.Request) (string, bool) {
	v := r.URL.Query()["on_behalf_of"]
	if len(v) != 1 || strings.TrimSpace(v[0]) == "" {
		writeError(w, http.StatusBadRequest, "on_behalf_of_required")
		return "", false
	}
	return v[0], true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("write: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}
