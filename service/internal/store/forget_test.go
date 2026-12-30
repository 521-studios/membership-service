package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func forget(t *testing.T, s *Store, sub string) (Person, error) {
	t.Helper()
	p, err := s.Person(context.Background(), sub)
	if err != nil {
		t.Fatalf("Person: %v", err)
	}
	_, err = s.Forget(context.Background(), p)
	return p, err
}

// naming returns the rows that hold sub anywhere, keys included.
func naming(f *fake, sub string) []string {
	var out []string
	for key, row := range f.rows {
		text := key[0] + " " + key[1]
		for _, v := range row {
			if s, ok := v.(*types.AttributeValueMemberS); ok {
				text += " " + s.Value
			}
		}
		if strings.Contains(text, sub) {
			out = append(out, text)
		}
	}
	return out
}

func gameIDs(games []Game) []string {
	var ids []string
	for _, g := range games {
		ids = append(ids, g.ID)
	}
	return ids
}

func TestForget(t *testing.T) {
	f := newFake()
	s := newStore(f)
	f.queryPage = 2
	at := "2026-12-27T00:00:00Z"
	put(t, s, game("5", 1, "bob", "bob"), Profile{Sub: "bob", Username: "bob"})
	before := maps.Clone(f.rows)
	archived := game("10", 1, "ann", "bob")
	archived.ArchivedAt = &at
	put(t, s, archived, Profile{Sub: "ann", Username: "a"})
	put(t, s, game("9", 1, "ann", "ann", "bob"))
	put(t, s, game("7", 1, "bob", "ann"))

	p, err := forget(t, s, "ann")
	var still *StillPlaysError
	if !errors.As(err, &still) || !reflect.DeepEqual(still.GameIDs, []string{"7"}) {
		t.Fatalf("still in game 7: %v", err)
	}
	if p.Profile == nil || p.Profile.Username != "a" || p.Rows != 4 ||
		!reflect.DeepEqual(gameIDs(p.Runs), []string{"9", "10"}) || !reflect.DeepEqual(gameIDs(p.Plays), []string{"7"}) {
		t.Errorf("person %+v", p)
	}
	if got := mine(f, "ann"); len(got) != 3 {
		t.Errorf("refusal deleted something: %v", got)
	}

	put(t, s, game("7", 2, "bob", "bob")) // Let's Roll's resend without ann
	before[k(metaKey("7"))], before[k(mineKey("bob", "7"))] = f.rows[k(metaKey("7"))], f.rows[k(mineKey("bob", "7"))]
	if _, err := forget(t, s, "ann"); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if got := naming(f, "ann"); len(got) != 0 {
		t.Errorf("rows still naming ann: %v", got)
	}
	if !reflect.DeepEqual(f.rows, before) {
		t.Errorf("bob's rows changed: %v, want %v", f.rows, before)
	}
	p, err = forget(t, s, "ann")
	if err != nil || p.Rows != 0 || p.Profile != nil || p.Runs != nil {
		t.Errorf("second run: %+v %v", p, err)
	}
	if len(f.notConsist) > 0 {
		t.Errorf("reads without ConsistentRead: %v", f.notConsist)
	}
}

// Handed to bob between the read and the delete: the game stays.
func TestForgetHandedOver(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "ann", "bob"), Profile{Sub: "ann"})
	f.beforeTx = func() { put(t, s, game("1", 2, "bob", "bob")) }
	var stale *StaleError
	if _, err := forget(t, s, "ann"); !errors.As(err, &stale) {
		t.Fatalf("err %v, want StaleError", err)
	}
	if g, ok, _ := s.Game(context.Background(), "1"); !ok || g.GMSub != "bob" {
		t.Errorf("game %+v %v", g, ok)
	}
	if _, err := forget(t, s, "ann"); err != nil || len(naming(f, "ann")) != 0 {
		t.Errorf("run again: %v, left %v", err, naming(f, "ann"))
	}
}

// A failed game delete leaves the person's rows, so a second run finds it.
func TestForgetRunAgain(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "ann", "bob"), Profile{Sub: "ann"})
	put(t, s, game("2", 1, "ann", "bob"))
	p, err := s.Person(context.Background(), "ann")
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, game("2", 2, "ann", "bob"))
	var stale *StaleError
	if n, err := s.Forget(context.Background(), p); n != 1 || !errors.As(err, &stale) {
		t.Fatalf("deleted %d, err %v; want 1 and StaleError", n, err)
	}
	if _, err := forget(t, s, "ann"); err != nil || len(naming(f, "ann")) != 0 {
		t.Errorf("run again: %v, left %v", err, naming(f, "ann"))
	}
}

// A game someone else deleted meanwhile isn't counted, and stops nothing.
func TestForgetCount(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "ann"), Profile{Sub: "ann"})
	put(t, s, game("2", 1, "ann"))
	p, err := s.Person(ctx, "ann")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, "1", 1); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Forget(ctx, p); n != 1 || err != nil || len(f.rows) != 0 {
		t.Errorf("deleted %d, err %v, left %d; want 1, nil, 0", n, err, len(f.rows))
	}
}

// A game sent again between its delete and the other rows' keeps its row.
func TestForgetGameComesBack(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "ann"), Profile{Sub: "ann"})
	f.beforeTx = func() { // the game's delete; the next one is the rows'
		f.beforeTx = func() { put(t, s, game("1", 2, "ann")) }
	}
	if _, err := forget(t, s, "ann"); err != nil {
		t.Fatal(err)
	}
	if got := mine(f, "ann"); !reflect.DeepEqual(got, []string{"1"}) {
		t.Errorf("ann's games %v: the game that came back can't be found", got)
	}
}

// Let's Roll resends the game without them while Person reads.
func TestPersonLeftMeanwhile(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "bob", "ann"))
	f.afterQuery = func() { put(t, s, game("1", 2, "bob", "bob")) }
	p, err := s.Person(context.Background(), "ann")
	if err != nil || p.Plays != nil || p.Runs != nil {
		t.Errorf("%+v %v", p, err)
	}
}

// Rows whose game is gone still go, more than one transaction's worth.
func TestForgetLeftoverRows(t *testing.T) {
	f := newFake()
	s := newStore(f)
	for i := range MaxTxItems + 1 {
		key := mineKey("ann", fmt.Sprint(i))
		f.rows[k(key)] = key
	}
	p, err := forget(t, s, "ann")
	if err != nil || p.Rows != MaxTxItems+1 || len(f.rows) != 0 {
		t.Errorf("err %v, rows %d, left %d", err, p.Rows, len(f.rows))
	}
	if !reflect.DeepEqual(f.txSizes, []int{MaxTxItems, 1}) {
		t.Errorf("transactions %v", f.txSizes)
	}
}

func TestForgetErrors(t *testing.T) {
	boom := errors.New("boom")
	for _, op := range []string{"Query", "BatchGetItem", "TransactWriteItems"} {
		f := newFake()
		s := newStore(f)
		put(t, s, game("1", 1, "ann"), Profile{Sub: "ann"})
		n := len(f.rows)
		f.fail[op] = boom
		p, err := s.Person(context.Background(), "ann")
		if err == nil {
			_, err = s.Forget(context.Background(), p)
		}
		if !errors.Is(err, boom) || len(f.rows) != n {
			t.Errorf("%s: err %v, rows %d of %d", op, err, len(f.rows), n)
		}
	}
	f := newFake()
	s := newStore(f)
	put(t, s, Game{ID: "1", GMSub: "bob", Version: 1}, Profile{Sub: "ann"})
	f.fail["BatchGetItem"] = boom // no games: the profile's read fails
	if _, err := s.Person(context.Background(), "ann"); !errors.Is(err, boom) {
		t.Errorf("profile read: %v", err)
	}
	delete(f.fail, "BatchGetItem")
	f.fail["TransactWriteItems"] = boom // no games: the rows' own delete fails
	if _, err := forget(t, s, "ann"); !errors.Is(err, boom) {
		t.Errorf("own rows: %v", err)
	}
	f = newFake()
	s = newStore(f)
	put(t, s, game("1", 1, "ann")) // no profile: the games' read fails, not the profile's
	f.fail["BatchGetItem"] = boom
	if _, err := s.Person(context.Background(), "ann"); !errors.Is(err, boom) {
		t.Errorf("games read: %v", err)
	}
	delete(f.fail, "BatchGetItem")
	f.rows[k(metaKey("1"))]["characters"] = str("{")
	if _, err := s.Person(context.Background(), "ann"); err == nil {
		t.Error("corrupt game: no error")
	}
}
