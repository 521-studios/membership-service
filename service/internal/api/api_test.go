package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/521studios/membership-service/internal/auth"
	"github.com/521studios/membership-service/internal/store"
)

// memStore keeps games by id; err fails every call. Put records what it
// was given so tests can check validation happened first.
type memStore struct {
	games   map[string]store.Game
	people  map[string]store.Profile
	err     error
	profErr error
	putErr  error
	puts    int
	delErr  error
}

func (m *memStore) Game(_ context.Context, id string) (store.Game, bool, error) {
	g, ok := m.games[id]
	return g, ok, m.err
}

func (m *memStore) Games(_ context.Context, sub string) ([]store.Game, error) {
	var out []store.Game
	for _, g := range m.games {
		if g.Member(sub) && g.ArchivedAt == nil {
			out = append(out, g)
		}
	}
	return out, m.err
}

func (m *memStore) Profiles(_ context.Context, subs []string) (map[string]store.Profile, error) {
	out := map[string]store.Profile{}
	for _, s := range subs {
		if p, ok := m.people[s]; ok {
			out[s] = p
		}
	}
	if m.profErr != nil {
		return nil, m.profErr
	}
	return out, m.err
}

func (m *memStore) Put(_ context.Context, g store.Game, people []store.Profile) (bool, error) {
	m.puts++
	if m.putErr != nil {
		return false, m.putErr
	}
	if m.games[g.ID].Version == g.Version {
		return false, nil
	}
	m.games[g.ID] = g
	for _, p := range people {
		m.people[p.Sub] = p
	}
	return true, nil
}

func (m *memStore) Versions(context.Context) ([]store.GameVersion, error) {
	var out []store.GameVersion
	for _, g := range m.games {
		out = append(out, store.GameVersion{ID: g.ID, Version: g.Version})
	}
	return out, m.err
}

func (m *memStore) Delete(_ context.Context, id string, version int64) (bool, error) {
	if m.delErr != nil {
		return false, m.delErr
	}
	g, ok := m.games[id]
	if !ok {
		return false, nil
	}
	if g.Version != version {
		return false, &store.StaleError{Stored: g.Version}
	}
	delete(m.games, id)
	return true, nil
}

// client scripts the token check by the X-Service-Token value: "read" and
// "write" carry that one scope, "down" is an unreachable issuer, anything
// else is refused.
func client(r *http.Request, scope string) (string, error) {
	switch tok := r.Header.Get(auth.ServiceTokenHeader); tok {
	case "down":
		return "", auth.ErrUnavailable
	case "read", "write":
		if "mem:"+tok != scope {
			return "", &auth.ScopeError{Scope: scope}
		}
		return tok + "-client", nil
	default:
		return "", fmt.Errorf("%w: bad token", auth.ErrUnauthorized)
	}
}

func pos(n int) *int { return &n }

func newServer() (*memStore, http.Handler) {
	m := &memStore{games: map[string]store.Game{}, people: map[string]store.Profile{}}
	m.games["10"] = store.Game{ID: "10", Name: "Ten", GMSub: "gm", Version: 3, Characters: []store.Character{
		{ID: "10", Name: "Late", OwnerSub: "a"},
		{ID: "9", Name: "Null", OwnerSub: "b"},
		{ID: "11", Name: "First", OwnerSub: "a", Position: pos(0)},
	}}
	m.people["a"] = store.Profile{Sub: "a", Username: "alice"}
	return m, noStore((&server{client: client, store: m}).routes())
}

func do(h http.Handler, method, target, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if token != "" {
		r.Header.Set(auth.ServiceTokenHeader, token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct{ Error string }
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return b.Error
}

func TestAuth(t *testing.T) {
	_, h := newServer()
	for _, tc := range []struct {
		method, target, token string
		status                int
		code                  string
	}{
		{"GET", "/api/membership/games?on_behalf_of=a", "write", 403, "insufficient_scope"},
		{"GET", "/api/membership/games/10?on_behalf_of=a", "write", 403, "insufficient_scope"},
		{"PUT", "/api/membership/games/10", "read", 403, "insufficient_scope"},
		{"GET", "/api/membership/games?on_behalf_of=a", "", 401, "invalid_token"},
		{"GET", "/api/membership/games?on_behalf_of=a", "forged", 401, "invalid_token"},
		{"GET", "/api/membership/games?on_behalf_of=a", "down", 500, "auth_unavailable"},
	} {
		w := do(h, tc.method, tc.target, tc.token, "{}")
		if w.Code != tc.status || errorCode(t, w) != tc.code {
			t.Errorf("%s %s as %q: %d %s", tc.method, tc.target, tc.token, w.Code, w.Body)
		}
	}
}

func TestOnBehalfOf(t *testing.T) {
	_, h := newServer()
	for _, q := range []string{"", "?on_behalf_of=", "?on_behalf_of=%20", "?on_behalf_of=a&on_behalf_of=b", "?sub=a"} {
		for _, path := range []string{"/api/membership/games", "/api/membership/games/10"} {
			w := do(h, "GET", path+q, "read", "")
			if w.Code != 400 || errorCode(t, w) != "on_behalf_of_required" {
				t.Errorf("%s%s: %d %s", path, q, w.Code, w.Body)
			}
		}
	}
}

func TestListGames(t *testing.T) {
	m, h := newServer()
	m.games["9"] = store.Game{ID: "9", Name: "Nine", GMSub: "a", Version: 1}
	w := do(h, "GET", "/api/membership/games?on_behalf_of=a", "read", "")
	var got []gameSummary
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	am := map[string]bool{got[0].ID: got[0].AmGM, got[1].ID: got[1].AmGM}
	if !reflect.DeepEqual(am, map[string]bool{"9": true, "10": false}) {
		t.Errorf("am_gm %v", am)
	}
	w = do(h, "GET", "/api/membership/games?on_behalf_of=nobody", "read", "")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("no games: %d %s", w.Code, w.Body)
	}
}

func TestGetGame(t *testing.T) {
	m, h := newServer()
	one, seven := int64(1), int64(7)
	m.people["gm"] = store.Profile{Sub: "gm", Username: "greta", UserID: &seven}
	m.people["a"] = store.Profile{Sub: "a", Username: "alice", UserID: &one}
	w := do(h, "GET", "/api/membership/games/10?on_behalf_of=gm", "read", "")
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var got gameOut
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := gameOut{gameSummary: gameSummary{ID: "10", Name: "Ten", AmGM: true}, GMSub: "gm", Version: m.games["10"].Version, Characters: []characterOut{
		{ID: "11", Name: "First", OwnerSub: "a", Username: "alice", Position: pos(0)},
		{ID: "9", Name: "Null", OwnerSub: "b"},
		{ID: "10", Name: "Late", OwnerSub: "a", Username: "alice"},
	}, People: []personOut{ // the GM, who has no character here, and each owner once
		{Sub: "gm", Username: "greta", UserID: &seven}, {Sub: "a", Username: "alice", UserID: &one}, {Sub: "b"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	for _, null := range []string{`"position":null`, `"archived_at":null`, `{"sub":"b","username":"","user_id":null}`} {
		if !strings.Contains(w.Body.String(), null) {
			t.Errorf("no %s: %s", null, w.Body)
		}
	}

	// An owner, not the GM, is told the same but for am_gm.
	w = do(h, "GET", "/api/membership/games/10?on_behalf_of=b", "read", "")
	want.AmGM = false
	got = gameOut{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("owner: %d %s", w.Code, w.Body)
	}
	// A GM with a character is still listed once.
	g := m.games["10"]
	g.Characters = append(slices.Clone(g.Characters), store.Character{ID: "12", Name: "GM", OwnerSub: "gm"})
	m.games["10"] = g
	w = do(h, "GET", "/api/membership/games/10?on_behalf_of=gm", "read", "")
	got = gameOut{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Characters) != 4 || !reflect.DeepEqual(got.People, want.People) {
		t.Errorf("GM with a character: %d %s", w.Code, w.Body)
	}
	// Not in the game, and no such game: the same 404.
	for _, target := range []string{"/api/membership/games/10?on_behalf_of=stranger", "/api/membership/games/99?on_behalf_of=gm"} {
		if w := do(h, "GET", target, "read", ""); w.Code != 404 || errorCode(t, w) != "game_not_found" {
			t.Errorf("%s: %d %s", target, w.Code, w.Body)
		}
	}
}

func TestArchivedGameStillAnswers(t *testing.T) {
	m, h := newServer()
	at := "2026-12-01T00:00:00Z"
	g := m.games["10"]
	g.ArchivedAt = &at
	m.games["10"] = g
	if w := do(h, "GET", "/api/membership/games/10?on_behalf_of=gm", "read", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"archived_at":"`+at+`"`) {
		t.Errorf("archived by id: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/api/membership/games?on_behalf_of=gm", "read", ""); strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("archived listed: %s", w.Body)
	}
}

func TestStoreErrors(t *testing.T) {
	m, h := newServer()
	m.err = errors.New("boom")
	for _, target := range []string{"/api/membership/games?on_behalf_of=gm", "/api/membership/games/10?on_behalf_of=gm"} {
		if w := do(h, "GET", target, "read", ""); w.Code != 500 || errorCode(t, w) != "store_error" {
			t.Errorf("%s: %d %s", target, w.Code, w.Body)
		}
	}
	m.err, m.profErr = nil, errors.New("boom")
	if w := do(h, "GET", "/api/membership/games/10?on_behalf_of=gm", "read", ""); w.Code != 500 || errorCode(t, w) != "store_error" {
		t.Errorf("profiles: %d %s", w.Code, w.Body)
	}
}

const validPut = `{"name":"Renamed","gm_sub":"gm","archived_at":null,"version":4,
 "characters":[{"id":"1","name":"","owner_sub":"a","position":null},{"id":"2","name":"x","owner_sub":"gm","position":2}],
 "profiles":[{"sub":"gm","username":"g","user_id":7},{"sub":"a","username":""}]}`

func TestPutGame(t *testing.T) {
	m, h := newServer()
	w := do(h, "PUT", "/api/membership/games/10", "write", validPut)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"written":true`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	g := m.games["10"]
	if g.Name != "Renamed" || g.ArchivedAt != nil || g.Version != 4 || len(g.Characters) != 2 || g.Characters[0].Position != nil ||
		*m.people["gm"].UserID != 7 || m.people["gm"].Username != "g" {
		t.Errorf("stored %+v %+v", g, m.people)
	}
	if w := do(h, "GET", "/api/membership/games?on_behalf_of=gm", "read", ""); !strings.Contains(w.Body.String(), `"name":"Renamed"`) {
		t.Errorf("list: %s", w.Body)
	}
	// The same version again writes nothing.
	if w := do(h, "PUT", "/api/membership/games/10", "write", validPut); w.Code != 200 || !strings.Contains(w.Body.String(), `"written":false`) {
		t.Errorf("repeat: %d %s", w.Code, w.Body)
	}
	at := strings.Replace(validPut, `"archived_at":null,"version":4`, `"archived_at":"2026-12-01T00:00:00Z","version":5`, 1)
	if w := do(h, "PUT", "/api/membership/games/10", "write", at); w.Code != 200 || *m.games["10"].ArchivedAt != "2026-12-01T00:00:00Z" {
		t.Errorf("archive: %d %s %+v", w.Code, w.Body, m.games["10"])
	}
	// A GM who owns no character is still a member and still needs a profile.
	noChar := strings.Replace(validPut, `"owner_sub":"gm"`, `"owner_sub":"a"`, 1)
	noChar = strings.Replace(noChar, `"version":4`, `"version":6`, 1)
	if w := do(h, "PUT", "/api/membership/games/10", "write", noChar); w.Code != 200 {
		t.Errorf("gm owns nothing: %d %s", w.Code, w.Body)
	}
	if w := do(h, "GET", "/api/membership/games/10?on_behalf_of=gm", "read", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"am_gm":true`) {
		t.Errorf("gm owns nothing, read: %d %s", w.Code, w.Body)
	}
	noGMProfile := strings.Replace(noChar, `{"sub":"gm","username":"g","user_id":7},`, ``, 1)
	if w := do(h, "PUT", "/api/membership/games/10", "write", noGMProfile); w.Code != 400 {
		t.Errorf("gm owns nothing, no gm profile: %d %s", w.Code, w.Body)
	}
}

func TestGameSystem(t *testing.T) {
	_, h := newServer()
	for i, tc := range []struct{ sent, want string }{
		{`"game_system":"pf2e",`, `"game_system":"pf2e"`},
		{``, `"game_system":null`}, // clears the stored value
		{`"game_system":"not-a-known-system",`, `"game_system":"not-a-known-system"`},
		{`"game_system":null,`, `"game_system":null`},
	} {
		body := strings.Replace(validPut, `"version":4`, fmt.Sprintf(`%s"version":%d`, tc.sent, i+4), 1)
		if w := do(h, "PUT", "/api/membership/games/10", "write", body); w.Code != 200 {
			t.Fatalf("put %q: %d %s", tc.sent, w.Code, w.Body)
		}
		for _, path := range []string{"/api/membership/games", "/api/membership/games/10"} {
			if w := do(h, "GET", path+"?on_behalf_of=gm", "read", ""); w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) {
				t.Errorf("%s after %q: %d %s", path, tc.sent, w.Code, w.Body)
			}
		}
	}
}

func TestPutGameOutcomes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{&store.StaleError{Stored: 9}, 409, "stale_version"},
		{store.ErrTooManyItems, 422, "too_many_member_changes"},
		{errors.New("boom"), 500, "store_error"},
	} {
		m, h := newServer()
		m.putErr = tc.err
		w := do(h, "PUT", "/api/membership/games/10", "write", validPut)
		if w.Code != tc.status || errorCode(t, w) != tc.code {
			t.Errorf("%v: %d %s", tc.err, w.Code, w.Body)
		}
		if tc.status == 409 && !strings.Contains(w.Body.String(), `"stored_version":9`) {
			t.Errorf("409 without stored version: %s", w.Body)
		}
	}
}

func TestPutGameValidation(t *testing.T) {
	edit := func(from, to string) string {
		if !strings.Contains(validPut, from) {
			panic(from)
		}
		return strings.Replace(validPut, from, to, 1)
	}
	for name, tc := range map[string]struct{ path, body string }{
		"id not digits":      {"/api/membership/games/abc", validPut},
		"id with sign":       {"/api/membership/games/-1", validPut},
		"version zero":       {"", edit(`"version":4`, `"version":0`)},
		"version negative":   {"", edit(`"version":4`, `"version":-4`)},
		"version fractional": {"", edit(`"version":4`, `"version":4.5`)},
		"version missing":    {"", edit(`"version":4,`, ``)},
		"no gm":              {"", edit(`"gm_sub":"gm"`, `"gm_sub":""`)},
		// The blank sub has a profile, so only the blank check refuses these.
		"blank gm":            {"", strings.NewReplacer(`"gm_sub":"gm"`, `"gm_sub":" "`, `{"sub":"a"`, `{"sub":" ","username":""},{"sub":"a"`).Replace(validPut)},
		"blank owner":         {"", strings.NewReplacer(`"owner_sub":"a"`, `"owner_sub":"\t"`, `{"sub":"a"`, `{"sub":"\t"`).Replace(validPut)},
		"blank character id":  {"", edit(`"id":"1"`, `"id":" "`)},
		"data after the body": {"", validPut + "x"},
		"a second object":     {"", validPut + "{}"},
		"no owner":            {"", edit(`"owner_sub":"a"`, `"owner_sub":""`)},
		"no character id":     {"", edit(`"id":"1"`, `"id":""`)},
		"duplicate character": {"", edit(`"id":"2"`, `"id":"1"`)},
		"missing profile":     {"", edit(`,{"sub":"a","username":""}`, ``)},
		"stranger profile":    {"", edit(`{"sub":"a","username":""}`, `{"sub":"a","username":""},{"sub":"z","username":""}`)},
		"duplicate profile":   {"", edit(`{"sub":"a","username":""}`, `{"sub":"a","username":""},{"sub":"a","username":""}`)},
		"not json":            {"", "{"},
	} {
		m, h := newServer()
		path := tc.path
		if path == "" {
			path = "/api/membership/games/10"
		}
		w := do(h, "PUT", path, "write", tc.body)
		if w.Code != 400 || m.puts != 0 {
			t.Errorf("%s: %d %s, puts %d", name, w.Code, w.Body, m.puts)
		}
	}
}

func TestPutGameTooLarge(t *testing.T) {
	m, h := newServer()
	body := edit413(MaxBody + 1)
	if w := do(h, "PUT", "/api/membership/games/10", "write", body); w.Code != 413 || m.puts != 0 {
		t.Errorf("%d bytes: %d %s", len(body), w.Code, w.Body)
	}
	// Padding after a valid body counts toward the cap.
	body = validPut + strings.Repeat(" ", MaxBody+1-len(validPut))
	if w := do(h, "PUT", "/api/membership/games/10", "write", body); w.Code != 413 || m.puts != 0 {
		t.Errorf("padded: %d %s", w.Code, w.Body)
	}
	// Exactly the cap is accepted: names may be long.
	body = edit413(MaxBody)
	if w := do(h, "PUT", "/api/membership/games/10", "write", body); w.Code != 200 {
		t.Errorf("%d bytes: %d %s", len(body), w.Code, w.Body)
	}
}

// edit413 is validPut with a game name long enough to make the body n bytes.
func edit413(n int) string {
	pad := n - len(validPut) + len("Renamed")
	return strings.Replace(validPut, `"name":"Renamed"`, `"name":"`+strings.Repeat("x", pad)+`"`, 1)
}

func TestNoStoreAndOriginGate(t *testing.T) {
	m := &memStore{games: map[string]store.Game{}, people: map[string]store.Profile{}}
	if _, err := New([]string{" ", ""}, auth.Services{}, m); err == nil {
		t.Error("New accepted an empty origin secret")
	}
	h, err := New([]string{"old", " new "}, auth.Services{}, m)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		origin, target string
		status         int
	}{
		{"", "/api/membership/healthz", 403},
		{"wrong", "/api/membership/healthz", 403},
		{"new", "/api/membership/healthz", 200},
		{"old", "/api/membership/healthz", 200},
		{"new", "/api/membership/nowhere", 404},
		{"new", "/api/membership/games/1?on_behalf_of=a", 401}, // Services{} refuses every token
	} {
		r := httptest.NewRequest("GET", tc.target, nil)
		r.Header.Set(OriginVerifyHeader, tc.origin)
		r.Header.Set(auth.ServiceTokenHeader, "x")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%q %s: %d, Cache-Control %q", tc.origin, tc.target, w.Code, w.Header().Get("Cache-Control"))
		}
	}
}

func TestOriginGateLog(t *testing.T) {
	var buf bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&buf)
	h, err := New([]string{"s3cret-old", "s3cret-new"}, auth.Services{}, &memStore{})
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{"", "s3cret-wrong"} {
		r := httptest.NewRequest("GET", "/api/membership/x%0Aforged", nil)
		r.Header.Set(OriginVerifyHeader, origin)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	got := buf.String()
	if strings.Count(got, "did not match") != 1 || strings.Contains(got, "s3cret") || strings.Count(got, "\n") != 1 {
		t.Fatalf("log = %q, want one quoted line without the secret", got)
	}
}

func TestGameVersions(t *testing.T) {
	m, h := newServer()
	if w := do(h, "GET", "/api/membership/game-versions", "read", ""); w.Code != 403 {
		t.Errorf("mem:read listed every game: %d", w.Code)
	}
	w := do(h, "GET", "/api/membership/game-versions", "write", "")
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"games":[{"id":"10","version":3}]}` {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	m.games = map[string]store.Game{}
	if w := do(h, "GET", "/api/membership/game-versions", "write", ""); strings.TrimSpace(w.Body.String()) != `{"games":[]}` {
		t.Errorf("empty: %s", w.Body)
	}
	m.err = errors.New("boom")
	if w := do(h, "GET", "/api/membership/game-versions", "write", ""); w.Code != 500 || errorCode(t, w) != "store_error" {
		t.Errorf("store error: %d %s", w.Code, w.Body)
	}
}

func TestDeleteGame(t *testing.T) {
	m, h := newServer()
	if w := do(h, "DELETE", "/api/membership/games/10?version=3", "read", ""); w.Code != 403 {
		t.Errorf("mem:read deleted: %d", w.Code)
	}
	for _, target := range []string{"games/10", "games/10?version=0", "games/10?version=-3", "games/10?version=x",
		"games/10?version=3&version=3", "games/1x?version=3", "games/10?version=99999999999999999999",
		"games/10?version=3&version=%zz", "games/10?version=%2B3"} {
		if w := do(h, "DELETE", "/api/membership/"+target, "write", ""); w.Code != 400 || errorCode(t, w) != "invalid_request" {
			t.Errorf("%s: %d %s", target, w.Code, w.Body)
		}
	}
	w := do(h, "DELETE", "/api/membership/games/10?version=2", "write", "")
	if w.Code != 409 || errorCode(t, w) != "stale_version" || !strings.Contains(w.Body.String(), `"stored_version":3`) {
		t.Errorf("other version: %d %s", w.Code, w.Body)
	}
	if _, ok := m.games["10"]; !ok {
		t.Fatal("deleted on a 409")
	}
	if w := do(h, "DELETE", "/api/membership/games/10?version=3", "write", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"deleted":true}` {
		t.Errorf("delete: %d %s", w.Code, w.Body)
	}
	if w := do(h, "DELETE", "/api/membership/games/10?version=3", "write", ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"deleted":false}` {
		t.Errorf("repeat: %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{store.ErrTooManyItems, 422, "too_many_member_changes"},
		{errors.New("boom"), 500, "store_error"},
	} {
		m.delErr = tc.err
		if w := do(h, "DELETE", "/api/membership/games/10?version=3", "write", ""); w.Code != tc.status || errorCode(t, w) != tc.code {
			t.Errorf("%v: %d %s", tc.err, w.Code, w.Body)
		}
	}
}
