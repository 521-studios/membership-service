package store

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Person is everything stored about one sub (oh8o9.3.3). Every game that
// names a sub has a USER# row for it, written in the same transaction, so
// that partition leads to all of it.
type Person struct {
	Sub     string
	Profile *Profile
	Runs    []Game
	Plays   []Game
	// Rows counts their USER# items, those whose game is gone included.
	Rows int

	keys []map[string]types.AttributeValue // of their rows, less those of games in Runs
}

// StillPlaysError: games other people run still name the person, so Let's
// Roll hasn't resent them without the person. Nothing was deleted.
type StillPlaysError struct{ GameIDs []string }

func (e *StillPlaysError) Error() string {
	return "store: Let's Roll hasn't resent these games without the person: " + strings.Join(e.GameIDs, ", ")
}

// Person reads all of sub's data, archived games included. A sub nobody has
// gives an empty Person.
func (s *Store) Person(ctx context.Context, sub string) (Person, error) {
	p := Person{Sub: sub}
	var metas []map[string]types.AttributeValue
	var sks []string
	hasProfile := false
	in := &dynamodb.QueryInput{
		TableName:                 &s.Table,
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": str("USER#" + sub)},
		ConsistentRead:            aws.Bool(true),
	}
	for {
		out, err := s.DB.Query(ctx, in)
		if err != nil {
			return Person{}, fmt.Errorf("store: list items of %s: %w", sub, err)
		}
		for _, it := range out.Items {
			sk, _ := getS(it, "sk")
			p.Rows++
			if id, ok := strings.CutPrefix(sk, "GAME#"); ok {
				metas = append(metas, metaKey(id))
			}
			hasProfile = hasProfile || sk == "PROFILE"
			sks = append(sks, sk)
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}

	if hasProfile {
		found, err := s.Profiles(ctx, []string{sub})
		if err != nil {
			return Person{}, err
		}
		if pr, ok := found[sub]; ok {
			p.Profile = &pr
		}
	}
	items, err := s.batchGet(ctx, metas)
	if err != nil {
		return Person{}, err
	}
	runs := map[string]bool{}
	for _, it := range items {
		g, err := parseGame(it)
		if err != nil {
			return Person{}, err
		}
		switch {
		case g.GMSub == sub:
			p.Runs = append(p.Runs, g)
			runs["GAME#"+g.ID] = true
		case g.Member(sub):
			p.Plays = append(p.Plays, g)
		}
	}
	for _, sk := range sks {
		if !runs[sk] {
			p.keys = append(p.keys, key("USER#"+sub, sk))
		}
	}
	for _, games := range [][]Game{p.Runs, p.Plays} {
		sort.Slice(games, func(i, j int) bool { return NumLess(games[i].ID, games[j].ID) })
	}
	return p, nil
}

// Forget deletes everything p holds: the games they run, for everyone in
// them, then their other rows. Each game goes only at the version p read, so
// one handed to another GM meanwhile is a *StaleError, not deleted. A game's
// row goes only with the game: without it, a game Let's Roll sent again would
// name the person and never be found. games counts the games deleted, on an
// error too; run it again from a new Person.
func (s *Store) Forget(ctx context.Context, p Person) (games int, err error) {
	if len(p.Plays) > 0 {
		e := &StillPlaysError{}
		for _, g := range p.Plays {
			e.GameIDs = append(e.GameIDs, g.ID)
		}
		return 0, e
	}
	for _, g := range p.Runs {
		deleted, err := s.Delete(ctx, g.ID, g.Version)
		if err != nil {
			return games, fmt.Errorf("store: forget game %s: %w", g.ID, err)
		}
		if deleted {
			games++
		}
	}
	for keys := p.keys; len(keys) > 0; {
		n := min(len(keys), MaxTxItems)
		tx := make([]types.TransactWriteItem, n)
		for i, k := range keys[:n] {
			tx[i].Delete = &types.Delete{TableName: &s.Table, Key: k}
		}
		if _, err := s.DB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: tx}); err != nil {
			return games, fmt.Errorf("store: delete items of %s: %w", p.Sub, err)
		}
		keys = keys[n:]
	}
	return games, nil
}
