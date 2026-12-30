package main

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/521studios/membership-service/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestParseArgs(t *testing.T) {
	o, err := parseArgs([]string{"-table", "t", "-sub", "7"})
	if err != nil || o != (options{table: "t", sub: "7"}) {
		t.Errorf("list: %+v %v", o, err)
	}
	if o, err := parseArgs([]string{"-table", "t", "-sub", "7", "-delete"}); err != nil || !o.del {
		t.Errorf("delete: %+v %v", o, err)
	}
	for _, args := range [][]string{{"-table", "t"}, {"-sub", "7"}, {"-table", "t", "-sub", "7", "x", "-delete"}, {"-table", "t", "-sub", "7", "-nope"}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

var errBoom = errors.New("boom")

// fakeDB holds one game, ann's, with bob in it. Any call it doesn't define
// panics on the nil DB.
type fakeDB struct {
	store.DB
	writes  int
	failAt  int // >0: that write fails
	failGet bool
	empty   bool
}

func item(kv ...string) map[string]types.AttributeValue {
	m := map[string]types.AttributeValue{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = &types.AttributeValueMemberS{Value: kv[i+1]}
	}
	return m
}

func annsGame() map[string]types.AttributeValue {
	g := item("pk", "GAME#1", "sk", "META", "name", "Vaults", "gm_sub", "ann", "characters",
		`[{"id":"1","name":"Mine","owner_sub":"ann","position":1},{"id":"2","name":"Theirs","owner_sub":"bob","position":2}]`)
	g["version"] = &types.AttributeValueMemberN{Value: "3"}
	return g
}

func (f *fakeDB) Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if f.failGet {
		return nil, errBoom
	}
	if f.empty {
		return &dynamodb.QueryOutput{}, nil
	}
	return &dynamodb.QueryOutput{Items: []map[string]types.AttributeValue{
		item("pk", "USER#ann", "sk", "GAME#1"), item("pk", "USER#ann", "sk", "PROFILE"),
	}}, nil
}

func (f *fakeDB) BatchGetItem(_ context.Context, in *dynamodb.BatchGetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.BatchGetItemOutput, error) {
	it := annsGame()
	if in.RequestItems["t"].Keys[0]["sk"].(*types.AttributeValueMemberS).Value == "PROFILE" {
		it = item("pk", "USER#ann", "sk", "PROFILE", "username", "ann-name")
	}
	return &dynamodb.BatchGetItemOutput{Responses: map[string][]map[string]types.AttributeValue{"t": {it}}}, nil
}

func (f *fakeDB) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: annsGame()}, nil
}

func (f *fakeDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	for _, it := range in.TransactItems {
		if it.Delete == nil || aws.ToString(it.Delete.TableName) != "t" {
			panic("not a delete on the table")
		}
	}
	f.writes++
	if f.writes == f.failAt {
		return nil, errBoom
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func TestRun(t *testing.T) {
	const counts = "profiles=1 games_run=1 games_played=0 user_rows=2\n"
	db := &fakeDB{}
	s := &store.Store{DB: db, Table: "t"}
	var out, errOut bytes.Buffer
	if err := run(context.Background(), s, options{table: "t", sub: "ann"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if db.writes != 0 {
		t.Error("listing wrote")
	}
	for _, want := range []string{`"username": "ann-name"`, `"role": "gm"`, `"name": "Vaults"`, `"name": "Mine"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("list lacks %s: %s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "bob") || strings.Contains(out.String(), "Theirs") {
		t.Errorf("list has someone else's character: %s", out.String())
	}
	if want := "sub ann on t: found " + counts; errOut.String() != want {
		t.Errorf("stderr %q, want %q", errOut.String(), want)
	}

	out.Reset()
	errOut.Reset()
	if err := run(context.Background(), s, options{table: "t", sub: "ann", del: true}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if db.writes != 2 || out.Len() != 0 || errOut.String() != "sub ann on t: deleted "+counts {
		t.Errorf("delete: writes %d, stdout %q, stderr %q", db.writes, out.String(), errOut.String())
	}
}

func TestRunErrors(t *testing.T) {
	for _, c := range []struct {
		db   *fakeDB
		want string
	}{
		{&fakeDB{failGet: true}, ""},
		{&fakeDB{failAt: 1}, "stopped after deleting 0 of 1 games"},
		{&fakeDB{failAt: 2}, "stopped after deleting 1 of 1 games"},
	} {
		var out, errOut bytes.Buffer
		err := run(context.Background(), &store.Store{DB: c.db, Table: "t"}, options{table: "t", sub: "ann", del: true}, &out, &errOut)
		if !errors.Is(err, errBoom) || !strings.Contains(err.Error(), c.want) || errOut.Len() != 0 {
			t.Errorf("want %q: err %v, stderr %q", c.want, err, errOut.String())
		}
	}
}

func TestRunNobody(t *testing.T) {
	var out, errOut bytes.Buffer
	err := run(context.Background(), &store.Store{DB: &fakeDB{empty: true}, Table: "t"}, options{table: "t", sub: "x"}, &out, &errOut)
	if err != nil || !strings.Contains(out.String(), `"profile": null`) || !strings.Contains(out.String(), `"games": []`) ||
		errOut.String() != "sub x on t: found profiles=0 games_run=0 games_played=0 user_rows=0\n" {
		t.Errorf("err %v, stdout %s, stderr %q", err, out.String(), errOut.String())
	}
}

func TestListingPlayer(t *testing.T) {
	at := "2026-12-27T00:00:00Z"
	own := store.Character{ID: "1", Name: "Mine", OwnerSub: "ann"}
	got := listing(store.Person{Sub: "ann", Plays: []store.Game{{ID: "7", Name: "G", GMSub: "bob", ArchivedAt: &at,
		Characters: []store.Character{own, {ID: "2", Name: "Theirs", OwnerSub: "bob"}}}}})
	want := personJSON{Sub: "ann", Games: []gameJSON{{ID: "7", Name: "G", Role: "player", ArchivedAt: &at, Characters: []store.Character{own}}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errBoom }

// A copy that wasn't written out in full must not look like one.
func TestRunListNotWritten(t *testing.T) {
	var errOut bytes.Buffer
	err := run(context.Background(), &store.Store{DB: &fakeDB{}, Table: "t"}, options{table: "t", sub: "ann"}, brokenWriter{}, &errOut)
	if !errors.Is(err, errBoom) || errOut.Len() != 0 {
		t.Errorf("err %v, stderr %q", err, errOut.String())
	}
}
