// Package store keeps games and the people in them in one DynamoDB table
// (521-architect membership-service.md, "Shape"):
//
//	GAME#<id>  / META       name, gm_sub, archived_at, version, characters (JSON)
//	USER#<sub> / GAME#<id>  nothing else: "my games", so a name is never stale
//	USER#<sub> / PROFILE    username, user_id
//
// Every read is consistent: Party Treasure reads a game straight after
// creating it, and a removed player loses access at the next request.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// MaxTxItems is DynamoDB's limit on one transaction.
const MaxTxItems = 100

const (
	putAttempts   = 5 // a PUT re-reads and retries when another lands first
	batchAttempts = 5 // a BatchGet retries its UnprocessedKeys
	batchKeys     = 100
)

var (
	// ErrTooManyItems: the change needs more than MaxTxItems writes in
	// one transaction. Nothing was written.
	ErrTooManyItems = errors.New("store: change needs more than 100 transaction items")
	// ErrUnprocessed: a BatchGet still had keys left after its retries.
	ErrUnprocessed = errors.New("store: batch read left keys unprocessed")
)

// StaleError: the stored game has a higher version than the one sent.
type StaleError struct{ Stored int64 }

func (e *StaleError) Error() string {
	return fmt.Sprintf("store: stored version %d is newer", e.Stored)
}

type Character struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	OwnerSub string `json:"owner_sub"`
	Position *int   `json:"position"`
}

type Game struct {
	ID         string
	Name       string
	GMSub      string
	ArchivedAt *string // as Rails sent it; nil = not archived
	Version    int64
	Characters []Character
}

// Member: sub is the GM or owns a character.
func (g *Game) Member(sub string) bool {
	if g.GMSub == sub {
		return true
	}
	for _, c := range g.Characters {
		if c.OwnerSub == sub {
			return true
		}
	}
	return false
}

func (g *Game) members() map[string]bool {
	m := map[string]bool{g.GMSub: true}
	for _, c := range g.Characters {
		m[c.OwnerSub] = true
	}
	return m
}

// SortCharacters orders by position, nulls last, then by id as a number.
func (g *Game) SortCharacters() {
	sort.SliceStable(g.Characters, func(i, j int) bool {
		a, b := g.Characters[i], g.Characters[j]
		switch {
		case a.Position == nil && b.Position == nil:
		case a.Position == nil:
			return false
		case b.Position == nil:
			return true
		case *a.Position != *b.Position:
			return *a.Position < *b.Position
		}
		return NumLess(a.ID, b.ID)
	})
}

// NumLess compares all-digit ids as numbers ("9" < "10") without parsing,
// so any length works. Ids with leading zeros compare by length first.
func NumLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

type Profile struct {
	Sub      string
	Username string
	UserID   *int64 // the lets-roll integer, if any
}

// DB is the DynamoDB calls the store makes.
type DB interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	BatchGetItem(context.Context, *dynamodb.BatchGetItemInput, ...func(*dynamodb.Options)) (*dynamodb.BatchGetItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

type Store struct {
	DB    DB
	Table string
	Sleep func(time.Duration) // nil = time.Sleep; between BatchGet retries
}

func str(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }

func key(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": str(pk), "sk": str(sk)}
}

func metaKey(id string) map[string]types.AttributeValue      { return key("GAME#"+id, "META") }
func mineKey(sub, id string) map[string]types.AttributeValue { return key("USER#"+sub, "GAME#"+id) }
func profileKey(sub string) map[string]types.AttributeValue  { return key("USER#"+sub, "PROFILE") }

func getS(item map[string]types.AttributeValue, name string) (string, bool) {
	v, ok := item[name].(*types.AttributeValueMemberS)
	if !ok {
		return "", false
	}
	return v.Value, true
}

func getN(item map[string]types.AttributeValue, name string) (int64, bool, error) {
	v, ok := item[name].(*types.AttributeValueMemberN)
	if !ok {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(v.Value, 10, 64)
	return n, true, err
}

func gameItem(g Game) (map[string]types.AttributeValue, error) {
	chars := g.Characters
	if chars == nil {
		chars = []Character{}
	}
	js, err := json.Marshal(chars)
	if err != nil {
		return nil, err
	}
	item := metaKey(g.ID)
	item["name"] = str(g.Name)
	item["gm_sub"] = str(g.GMSub)
	item["version"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(g.Version, 10)}
	item["characters"] = str(string(js))
	if g.ArchivedAt != nil {
		item["archived_at"] = str(*g.ArchivedAt)
	}
	return item, nil
}

func parseGame(item map[string]types.AttributeValue) (Game, error) {
	pk, _ := getS(item, "pk")
	g := Game{ID: strings.TrimPrefix(pk, "GAME#")}
	g.Name, _ = getS(item, "name")
	g.GMSub, _ = getS(item, "gm_sub")
	if a, ok := getS(item, "archived_at"); ok {
		g.ArchivedAt = &a
	}
	v, _, err := getN(item, "version")
	if err != nil {
		return Game{}, fmt.Errorf("store: game %s version: %w", g.ID, err)
	}
	g.Version = v
	js, _ := getS(item, "characters")
	if err := json.Unmarshal([]byte(js), &g.Characters); err != nil {
		return Game{}, fmt.Errorf("store: game %s characters: %w", g.ID, err)
	}
	return g, nil
}

// Game returns the stored game; ok is false if there is none.
func (s *Store) Game(ctx context.Context, id string) (g Game, ok bool, err error) {
	out, err := s.DB.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: metaKey(id), ConsistentRead: aws.Bool(true)})
	if err != nil || out.Item == nil {
		return Game{}, false, err
	}
	g, err = parseGame(out.Item)
	return g, err == nil, err
}

// Put replaces the game with g and writes the people's profiles, if g is
// newer than what is stored. written is false, with no error, for the same
// version repeated; an older one is a *StaleError. Nothing is written in
// either case, so an old send can't put back an old username.
//
// Profiles go first, outside the transaction (it holds 100 items at most):
// a failed profile write fails the Put before the game changes.
// ponytail: if a newer send lands between this send's version check and its
// profile writes, this send's (older) usernames can win until the next send;
// a version per profile if usernames ever matter more than a display name.
func (s *Store) Put(ctx context.Context, g Game, people []Profile) (written bool, err error) {
	newItem, err := gameItem(g)
	if err != nil {
		return false, err
	}
	for range putAttempts {
		old, exists, err := s.Game(ctx, g.ID)
		if err != nil {
			return false, err
		}
		if exists && old.Version >= g.Version {
			if old.Version == g.Version {
				return false, nil
			}
			return false, &StaleError{Stored: old.Version}
		}
		tx := []types.TransactWriteItem{{Put: &types.Put{TableName: &s.Table, Item: newItem}}}
		if exists {
			tx[0].Put.ConditionExpression = aws.String("version = :read")
			tx[0].Put.ExpressionAttributeValues = map[string]types.AttributeValue{":read": &types.AttributeValueMemberN{Value: strconv.FormatInt(old.Version, 10)}}
		} else {
			tx[0].Put.ConditionExpression = aws.String("attribute_not_exists(pk)")
		}
		was, now := old.members(), g.members()
		if !exists {
			was = map[string]bool{}
		}
		for sub := range now {
			if !was[sub] {
				tx = append(tx, types.TransactWriteItem{Put: &types.Put{TableName: &s.Table, Item: mineKey(sub, g.ID)}})
			}
		}
		for sub := range was {
			if !now[sub] {
				tx = append(tx, types.TransactWriteItem{Delete: &types.Delete{TableName: &s.Table, Key: mineKey(sub, g.ID)}})
			}
		}
		if len(tx) > MaxTxItems {
			return false, ErrTooManyItems
		}
		for _, p := range people {
			if err := s.putProfile(ctx, p); err != nil {
				return false, err
			}
		}
		_, err = s.DB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: tx})
		var cancelled *types.TransactionCanceledException
		if !errors.As(err, &cancelled) {
			return err == nil, err
		}
		// Another send landed between the read and the write: read again.
	}
	return false, fmt.Errorf("store: game %s: still contended after %d attempts", g.ID, putAttempts)
}

func (s *Store) putProfile(ctx context.Context, p Profile) error {
	item := profileKey(p.Sub)
	item["username"] = str(p.Username)
	if p.UserID != nil {
		item["user_id"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(*p.UserID, 10)}
	}
	_, err := s.DB.PutItem(ctx, &dynamodb.PutItemInput{TableName: &s.Table, Item: item})
	return err
}

// Profiles returns the stored profiles of subs, by sub. A sub with no
// profile is left out.
func (s *Store) Profiles(ctx context.Context, subs []string) (map[string]Profile, error) {
	keys := make([]map[string]types.AttributeValue, 0, len(subs))
	seen := map[string]bool{}
	for _, sub := range subs {
		if !seen[sub] {
			seen[sub] = true
			keys = append(keys, profileKey(sub))
		}
	}
	items, err := s.batchGet(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Profile, len(items))
	for _, it := range items {
		pk, _ := getS(it, "pk")
		p := Profile{Sub: strings.TrimPrefix(pk, "USER#")}
		p.Username, _ = getS(it, "username")
		id, ok, err := getN(it, "user_id")
		if err != nil {
			return nil, fmt.Errorf("store: profile %s user_id: %w", p.Sub, err)
		}
		if ok {
			p.UserID = &id
		}
		out[p.Sub] = p
	}
	return out, nil
}

// Games returns sub's unarchived games, ordered by id as a number. A game
// is checked again after it is read, because a Put can land between the
// "my games" query and the read of the game.
func (s *Store) Games(ctx context.Context, sub string) ([]Game, error) {
	var keys []map[string]types.AttributeValue
	in := &dynamodb.QueryInput{
		TableName:              &s.Table,
		KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :g)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": str("USER#" + sub), ":g": str("GAME#"),
		},
		ConsistentRead: aws.Bool(true),
	}
	for {
		out, err := s.DB.Query(ctx, in)
		if err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			sk, _ := getS(it, "sk")
			keys = append(keys, metaKey(strings.TrimPrefix(sk, "GAME#")))
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
	items, err := s.batchGet(ctx, keys)
	if err != nil {
		return nil, err
	}
	games := make([]Game, 0, len(items))
	for _, it := range items {
		g, err := parseGame(it)
		if err != nil {
			return nil, err
		}
		if g.ArchivedAt == nil && g.Member(sub) {
			games = append(games, g)
		}
	}
	sort.Slice(games, func(i, j int) bool { return NumLess(games[i].ID, games[j].ID) })
	return games, nil
}

// batchGet reads keys consistently, 100 at a time, retrying
// UnprocessedKeys. It never returns a partial result as complete.
func (s *Store) batchGet(ctx context.Context, keys []map[string]types.AttributeValue) ([]map[string]types.AttributeValue, error) {
	sleep := s.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	var items []map[string]types.AttributeValue
	for len(keys) > 0 {
		n := min(len(keys), batchKeys)
		pending := map[string]types.KeysAndAttributes{s.Table: {Keys: keys[:n], ConsistentRead: aws.Bool(true)}}
		keys = keys[n:]
		for attempt := 0; len(pending) > 0; attempt++ {
			if attempt == batchAttempts {
				return nil, ErrUnprocessed
			}
			if attempt > 0 {
				sleep(time.Duration(attempt*attempt) * 25 * time.Millisecond)
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			out, err := s.DB.BatchGetItem(ctx, &dynamodb.BatchGetItemInput{RequestItems: pending})
			if err != nil {
				return nil, err
			}
			items = append(items, out.Responses[s.Table]...)
			pending = out.UnprocessedKeys
		}
	}
	return items, nil
}
