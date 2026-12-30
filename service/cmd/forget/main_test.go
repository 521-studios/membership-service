package main

import (
	"bytes"
	"context"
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
	for _, args := range [][]string{{"-table", "t"}, {"-sub", "7"}, {"-table", "t", "-sub", "7", "x", "-delete"}, {"-nope"}} {
		if _, err := parseArgs(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

// fakeDB holds one game, ann's, with bob in it. Any call it doesn't define
// panics on the nil DB.
type fakeDB struct {
	store.DB
	writes int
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
