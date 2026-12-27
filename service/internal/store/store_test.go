package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fake is one table in memory. It honours only the exact conditions the
// store writes, so a changed expression stops being enforced and the tests
// fail. It's called from one goroutine; races are staged with the hooks.
type fake struct {
	rows        map[[2]string]map[string]types.AttributeValue
	beforeTx    func()           // runs once, between a Put's read and its transaction
	afterQuery  func()           // runs once, between Games' query and its BatchGet
	unprocessed int              // BatchGet calls that hold back their last key
	notConsist  []string         // reads made without ConsistentRead
	batchSizes  []int            // keys per BatchGetItem call
	txSizes     []int            // items per transaction
	queryPage   int              // >0: Query returns pages of this many
	cancel      string           // non-empty: every transaction is cancelled, this reason on its last item
	fail        map[string]error // by operation name: that call fails
	calls       map[string]int
}

func newFake() *fake {
	return &fake{rows: map[[2]string]map[string]types.AttributeValue{}, calls: map[string]int{}, fail: map[string]error{}}
}

func k(m map[string]types.AttributeValue) [2]string {
	return [2]string{m["pk"].(*types.AttributeValueMemberS).Value, m["sk"].(*types.AttributeValueMemberS).Value}
}

func (f *fake) consistent(op string, c *bool) {
	if !aws.ToBool(c) {
		f.notConsist = append(f.notConsist, op)
	}
}

func (f *fake) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.calls["GetItem"]++
	if err := f.fail["GetItem"]; err != nil {
		return nil, err
	}
	f.consistent("GetItem", in.ConsistentRead)
	return &dynamodb.GetItemOutput{Item: f.rows[k(in.Key)]}, nil
}

func (f *fake) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	f.calls["PutItem"]++
	if err := f.fail["PutItem"]; err != nil {
		return nil, err
	}
	if in.ConditionExpression != nil {
		panic("unexpected PutItem condition")
	}
	f.rows[k(in.Item)] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

func (f *fake) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if err := f.fail["Query"]; err != nil {
		return nil, err
	}
	f.consistent("Query", in.ConsistentRead)
	if aws.ToString(in.KeyConditionExpression) != "pk = :pk AND begins_with(sk, :g)" {
		panic("unexpected key condition")
	}
	pk := in.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value
	prefix := in.ExpressionAttributeValues[":g"].(*types.AttributeValueMemberS).Value
	var ks [][2]string
	for key := range f.rows {
		if key[0] == pk && strings.HasPrefix(key[1], prefix) {
			ks = append(ks, key)
		}
	}
	sort.Slice(ks, func(i, j int) bool { return ks[i][1] < ks[j][1] })
	if in.ExclusiveStartKey != nil {
		start := k(in.ExclusiveStartKey)
		for len(ks) > 0 && ks[0][1] <= start[1] {
			ks = ks[1:]
		}
	}
	out := &dynamodb.QueryOutput{}
	if f.queryPage > 0 && len(ks) > f.queryPage {
		ks = ks[:f.queryPage]
		out.LastEvaluatedKey = key(ks[len(ks)-1][0], ks[len(ks)-1][1])
	}
	for _, key := range ks {
		out.Items = append(out.Items, f.rows[key])
	}
	if f.afterQuery != nil && out.LastEvaluatedKey == nil {
		h := f.afterQuery
		f.afterQuery = nil
		h()
	}
	return out, nil
}

func (f *fake) BatchGetItem(_ context.Context, in *dynamodb.BatchGetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.BatchGetItemOutput, error) {
	if err := f.fail["BatchGetItem"]; err != nil {
		return nil, err
	}
	out := &dynamodb.BatchGetItemOutput{Responses: map[string][]map[string]types.AttributeValue{}}
	for table, ka := range in.RequestItems {
		seen := map[[2]string]bool{}
		for _, key := range ka.Keys {
			if seen[k(key)] {
				panic("duplicate key in BatchGetItem: DynamoDB rejects it")
			}
			seen[k(key)] = true
		}
		f.consistent("BatchGetItem", ka.ConsistentRead)
		f.batchSizes = append(f.batchSizes, len(ka.Keys))
		keys := ka.Keys
		if f.unprocessed > 0 && len(keys) > 0 {
			f.unprocessed--
			out.UnprocessedKeys = map[string]types.KeysAndAttributes{table: {Keys: keys[len(keys)-1:], ConsistentRead: ka.ConsistentRead}}
			keys = keys[:len(keys)-1]
		}
		for _, key := range keys {
			if it, ok := f.rows[k(key)]; ok {
				out.Responses[table] = append(out.Responses[table], it)
			}
		}
	}
	return out, nil
}

func (f *fake) holds(p *types.Put) bool {
	row, exists := f.rows[k(p.Item)]
	switch aws.ToString(p.ConditionExpression) {
	case "":
		return true
	case "attribute_not_exists(pk)":
		return !exists
	case "version = :read":
		return exists && row["version"].(*types.AttributeValueMemberN).Value == p.ExpressionAttributeValues[":read"].(*types.AttributeValueMemberN).Value
	}
	panic("unexpected condition " + aws.ToString(p.ConditionExpression))
}

func (f *fake) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if f.beforeTx != nil {
		h := f.beforeTx
		f.beforeTx = nil
		h()
	}
	if err := f.fail["TransactWriteItems"]; err != nil {
		return nil, err
	}
	f.txSizes = append(f.txSizes, len(in.TransactItems))
	if f.cancel != "" {
		return nil, cancelled(len(in.TransactItems), len(in.TransactItems)-1, f.cancel)
	}
	for i, it := range in.TransactItems {
		if it.Put != nil && !f.holds(it.Put) {
			return nil, cancelled(len(in.TransactItems), i, "ConditionalCheckFailed")
		}
		if it.Delete != nil && it.Delete.ConditionExpression != nil {
			panic("unexpected delete condition")
		}
	}
	for _, it := range in.TransactItems {
		if it.Put != nil {
			f.rows[k(it.Put.Item)] = it.Put.Item
		} else {
			delete(f.rows, k(it.Delete.Key))
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

// cancelled is DynamoDB's answer to a cancelled transaction: one reason per
// item, "None" for the items that weren't the cause.
func cancelled(n, at int, code string) error {
	reasons := make([]types.CancellationReason, n)
	for i := range reasons {
		reasons[i].Code = aws.String("None")
	}
	reasons[at].Code = aws.String(code)
	return &types.TransactionCanceledException{Message: aws.String("Transaction cancelled"), CancellationReasons: reasons}
}

func pos(n int) *int { return &n }

func newStore(f *fake) *Store {
	return &Store{DB: f, Table: "t", Sleep: func(time.Duration) {}}
}

func game(id string, v int64, gm string, owners ...string) Game {
	g := Game{ID: id, Name: "Game " + id, GMSub: gm, Version: v}
	for i, o := range owners {
		g.Characters = append(g.Characters, Character{ID: fmt.Sprint(i + 1), Name: "c", OwnerSub: o, Position: pos(i)})
	}
	return g
}

func mine(f *fake, sub string) []string {
	var ids []string
	for key := range f.rows {
		if key[0] == "USER#"+sub && strings.HasPrefix(key[1], "GAME#") {
			ids = append(ids, strings.TrimPrefix(key[1], "GAME#"))
		}
	}
	sort.Strings(ids)
	return ids
}

func put(t *testing.T, s *Store, g Game, people ...Profile) bool {
	t.Helper()
	w, err := s.Put(context.Background(), g, people)
	if err != nil {
		t.Fatalf("Put v%d: %v", g.Version, err)
	}
	return w
}

func TestPutRoundTrip(t *testing.T) {
	f := newFake()
	s := newStore(f)
	at := "2026-12-27T00:00:00Z"
	g := game("7", 3, "gm", "p1")
	g.ArchivedAt = &at
	g.Characters = append(g.Characters, Character{ID: "9", Name: "", OwnerSub: "gm"}) // blank name, null position
	if !put(t, s, g) {
		t.Fatal("first Put not written")
	}
	got, ok, err := s.Game(context.Background(), "7")
	if err != nil || !ok {
		t.Fatalf("Game: %v %v", ok, err)
	}
	if !reflect.DeepEqual(got, g) {
		t.Errorf("got %+v, want %+v", got, g)
	}
	if _, ok, _ := s.Game(context.Background(), "8"); ok {
		t.Error("unknown game found")
	}
	if len(f.notConsist) > 0 {
		t.Errorf("reads without ConsistentRead: %v", f.notConsist)
	}
}

func TestPutSameVersionTwice(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 5, "gm", "a"))
	f.calls = map[string]int{}
	if put(t, s, game("1", 5, "gm", "b"), Profile{Sub: "b", Username: "new"}) {
		t.Error("repeat was written")
	}
	if f.calls["PutItem"] != 0 || len(f.txSizes) != 1 {
		t.Errorf("repeat wrote: puts %d, txs %d", f.calls["PutItem"], len(f.txSizes))
	}
	if got := mine(f, "a"); len(got) != 1 {
		t.Errorf("a's games %v", got)
	}
}

func TestPutLateLowerVersion(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 9, "gm", "a"), Profile{Sub: "a", Username: "current"})
	_, err := s.Put(context.Background(), game("1", 4, "gm", "b"), []Profile{{Sub: "a", Username: "old"}})
	var stale *StaleError
	if !errors.As(err, &stale) || stale.Stored != 9 {
		t.Fatalf("err %v, want StaleError{9}", err)
	}
	p, _ := s.Profiles(context.Background(), []string{"a"})
	if p["a"].Username != "current" {
		t.Errorf("stale send wrote profile: %q", p["a"].Username)
	}
	if mine(f, "b") != nil {
		t.Error("stale send added b")
	}
}

func TestPutRace(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "gm", "a"))
	// v2 reads v1, then v3 lands before v2's transaction.
	f.beforeTx = func() { put(t, s, game("1", 3, "gm", "c")) }
	_, err := s.Put(context.Background(), game("1", 2, "gm", "b"), nil)
	var stale *StaleError
	if !errors.As(err, &stale) || stale.Stored != 3 {
		t.Fatalf("err %v, want StaleError{3}", err)
	}
	if got, _, _ := s.Game(context.Background(), "1"); got.Version != 3 || got.Characters[0].OwnerSub != "c" {
		t.Errorf("stored %+v", got)
	}
	if mine(f, "b") != nil || mine(f, "a") != nil || mine(f, "c") == nil {
		t.Errorf("my games: a %v b %v c %v", mine(f, "a"), mine(f, "b"), mine(f, "c"))
	}

	// A newer send that loses the race retries and wins.
	f.beforeTx = func() { put(t, s, game("1", 4, "gm", "d")) }
	if !put(t, s, game("1", 5, "gm", "e")) {
		t.Fatal("v5 not written")
	}
	if mine(f, "d") != nil || mine(f, "e") == nil {
		t.Errorf("my games: d %v e %v", mine(f, "d"), mine(f, "e"))
	}
}

func TestPutMembers(t *testing.T) {
	f := newFake()
	s := newStore(f)
	// A GM with no character; someone both GM and owner; an owner of two.
	put(t, s, game("1", 1, "gm"))
	put(t, s, game("2", 1, "gm", "gm", "a", "a"))
	if got := mine(f, "gm"); !reflect.DeepEqual(got, []string{"1", "2"}) {
		t.Errorf("gm %v", got)
	}
	if f.txSizes[1] != 3 { // META + gm + a, once each
		t.Errorf("tx size %d, want 3", f.txSizes[1])
	}
	// a loses one character, keeps the other: still in the game.
	put(t, s, game("2", 2, "gm", "gm", "a"))
	if mine(f, "a") == nil {
		t.Error("a removed while still owning a character")
	}
	if f.txSizes[2] != 1 { // only META changes
		t.Errorf("tx size %d, want 1", f.txSizes[2])
	}
	// a removed entirely; GM changes hands.
	put(t, s, game("2", 3, "b"))
	if mine(f, "a") != nil || mine(f, "b") == nil || !reflect.DeepEqual(mine(f, "gm"), []string{"1"}) {
		t.Errorf("a %v b %v gm %v", mine(f, "a"), mine(f, "b"), mine(f, "gm"))
	}
}

func TestPutTooManyItems(t *testing.T) {
	f := newFake()
	s := newStore(f)
	owners := make([]string, MaxTxItems) // 100 new owners + META = 101
	for i := range owners {
		owners[i] = fmt.Sprint("u", i)
	}
	_, err := s.Put(context.Background(), game("1", 1, owners[0], owners...), []Profile{{Sub: "u0"}})
	if !errors.Is(err, ErrTooManyItems) {
		t.Fatalf("err %v", err)
	}
	if len(f.rows) != 0 {
		t.Errorf("wrote %d rows", len(f.rows))
	}
	// 99 owners fit: only changed items count, so growing by one later fits too.
	put(t, s, game("1", 1, owners[0], owners[:MaxTxItems-1]...))
	put(t, s, game("1", 2, owners[0], owners...))
}

func TestPutProfileFailure(t *testing.T) {
	f := newFake()
	s := newStore(f)
	f.fail["PutItem"] = errors.New("boom")
	if _, err := s.Put(context.Background(), game("1", 1, "gm"), []Profile{{Sub: "gm", Username: "g"}}); err == nil {
		t.Fatal("no error")
	}
	if len(f.rows) != 0 {
		t.Error("game written after failed profile")
	}
}

func TestProfiles(t *testing.T) {
	f := newFake()
	s := newStore(f)
	id := int64(42)
	put(t, s, game("1", 1, "gm"), Profile{Sub: "gm", Username: "gamemaster", UserID: &id}, Profile{Sub: "x", Username: "ex"})
	got, err := s.Profiles(context.Background(), []string{"gm", "x", "gm", "missing"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Profile{"gm": {Sub: "gm", Username: "gamemaster", UserID: &id}, "x": {Sub: "x", Username: "ex"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestGames(t *testing.T) {
	f := newFake()
	s := newStore(f)
	at := "2026-01-01T00:00:00Z"
	put(t, s, game("10", 1, "gm", "a"))
	put(t, s, game("9", 1, "a"))
	arch := game("11", 1, "gm", "a")
	arch.ArchivedAt = &at
	put(t, s, arch)
	put(t, s, game("12", 1, "gm", "b"))
	gs, err := s.Games(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range gs {
		ids = append(ids, g.ID)
	}
	if !reflect.DeepEqual(ids, []string{"9", "10"}) {
		t.Errorf("ids %v", ids)
	}
	if len(f.notConsist) > 0 {
		t.Errorf("reads without ConsistentRead: %v", f.notConsist)
	}
}

func TestGamesRechecksMembership(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "gm", "a"))
	f.afterQuery = func() { put(t, s, game("1", 2, "gm", "b")) }
	gs, err := s.Games(context.Background(), "a")
	if err != nil || len(gs) != 0 {
		t.Errorf("games %+v, err %v", gs, err)
	}
}

func TestGamesPagesAndBatches(t *testing.T) {
	f := newFake()
	s := newStore(f)
	for i := range 250 {
		put(t, s, game(fmt.Sprint(i+1), 1, "a"))
	}
	f.queryPage = 70
	f.unprocessed = 2
	gs, err := s.Games(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(gs) != 250 {
		t.Errorf("%d games", len(gs))
	}
	for _, n := range f.batchSizes {
		if n > 100 {
			t.Errorf("batch of %d keys", n)
		}
	}
	if gs[0].ID != "1" || gs[249].ID != "250" {
		t.Errorf("order: first %s last %s", gs[0].ID, gs[249].ID)
	}
}

func TestBatchGetNeverShort(t *testing.T) {
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "a"))
	f.unprocessed = batchAttempts
	if _, err := s.Games(context.Background(), "a"); !errors.Is(err, ErrUnprocessed) {
		t.Errorf("err %v, want ErrUnprocessed", err)
	}
}

func TestSortCharacters(t *testing.T) {
	g := Game{Characters: []Character{
		{ID: "10"}, {ID: "9"}, {ID: "3", Position: pos(2)}, {ID: "2", Position: pos(1)}, {ID: "1", Position: pos(2)},
	}}
	g.SortCharacters()
	var ids []string
	for _, c := range g.Characters {
		ids = append(ids, c.ID)
	}
	if want := []string{"2", "1", "3", "9", "10"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("got %v, want %v", ids, want)
	}
}

func TestPutFirstSendsRace(t *testing.T) {
	f := newFake()
	s := newStore(f)
	// v2 finds no game; v1 creates it before v2's transaction.
	f.beforeTx = func() { put(t, s, game("1", 1, "gm", "a")) }
	if !put(t, s, game("1", 2, "gm", "b")) {
		t.Fatal("v2 not written")
	}
	if got, _, _ := s.Game(context.Background(), "1"); got.Version != 2 {
		t.Errorf("stored v%d", got.Version)
	}
	if mine(f, "a") != nil || mine(f, "b") == nil {
		t.Errorf("my games: a %v b %v", mine(f, "a"), mine(f, "b"))
	}
}

func TestPutCancelReasons(t *testing.T) {
	for _, tc := range []struct {
		code     string
		attempts int
		want     error
	}{
		{"ConditionalCheckFailed", putAttempts, ErrContended},
		{"TransactionConflict", putAttempts, ErrContended},
		{"ThrottlingError", 1, nil},
	} {
		f := newFake()
		s := newStore(f)
		f.cancel = tc.code // on the my-games put, not META: every reason is read
		written, err := s.Put(context.Background(), game("1", 1, "gm"), nil)
		var c *types.TransactionCanceledException
		switch {
		case written || err == nil:
			t.Errorf("%s: written %v, err %v", tc.code, written, err)
		case tc.want != nil && !errors.Is(err, tc.want):
			t.Errorf("%s: err %v, want %v", tc.code, err, tc.want)
		case tc.want == nil && !errors.As(err, &c):
			t.Errorf("%s: err %v lost the cancellation", tc.code, err)
		}
		if len(f.txSizes) != tc.attempts {
			t.Errorf("%s: %d attempts, want %d", tc.code, len(f.txSizes), tc.attempts)
		}
	}
}

func TestStoreErrors(t *testing.T) {
	boom := errors.New("boom")
	ctx := context.Background()
	for _, op := range []string{"GetItem", "TransactWriteItems", "Query", "BatchGetItem"} {
		f := newFake()
		s := newStore(f)
		put(t, s, game("1", 1, "a"))
		f.fail[op] = boom
		written, putErr := s.Put(ctx, game("1", 2, "a", "b"), nil)
		_, gamesErr := s.Games(ctx, "a")
		_, profErr := s.Profiles(ctx, []string{"a"})
		_, _, gameErr := s.Game(ctx, "1")
		got := map[string]error{"Put": putErr, "Games": gamesErr, "Profiles": profErr, "Game": gameErr}
		want := map[string][]string{
			"GetItem":            {"Put", "Game"},
			"TransactWriteItems": {"Put"},
			"Query":              {"Games"},
			"BatchGetItem":       {"Games", "Profiles"},
		}[op]
		for name, err := range got {
			if errors.Is(err, boom) != contains(want, name) {
				t.Errorf("%s failing: %s err %v", op, name, err)
			}
		}
		if !contains(want, "Put") {
			continue
		}
		if written {
			t.Errorf("%s failing: Put reported written", op)
		}
		f.fail = map[string]error{}
		if g, _, _ := s.Game(ctx, "1"); g.Version != 1 || mine(f, "b") != nil {
			t.Errorf("%s failing: stored v%d, b's games %v", op, g.Version, mine(f, "b"))
		}
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func TestCorruptRows(t *testing.T) {
	ctx := context.Background()
	for name, mutate := range map[string]func(map[string]types.AttributeValue){
		"version":    func(it map[string]types.AttributeValue) { it["version"] = &types.AttributeValueMemberN{Value: "x"} },
		"characters": func(it map[string]types.AttributeValue) { it["characters"] = str("{") },
	} {
		f := newFake()
		s := newStore(f)
		put(t, s, game("1", 1, "a"))
		mutate(f.rows[[2]string{"GAME#1", "META"}])
		if _, _, err := s.Game(ctx, "1"); err == nil {
			t.Errorf("%s: Game read a corrupt row", name)
		}
		if _, err := s.Games(ctx, "a"); err == nil {
			t.Errorf("%s: Games read a corrupt row", name)
		}
		if _, err := s.Put(ctx, game("1", 2, "a"), nil); err == nil {
			t.Errorf("%s: Put over a corrupt row", name)
		}
	}
	f := newFake()
	s := newStore(f)
	put(t, s, game("1", 1, "a"), Profile{Sub: "a"})
	f.rows[[2]string{"USER#a", "PROFILE"}]["user_id"] = &types.AttributeValueMemberN{Value: "x"}
	if _, err := s.Profiles(ctx, []string{"a"}); err == nil {
		t.Error("Profiles read a corrupt user_id")
	}
}

func TestBatchGetBackoffAndCancel(t *testing.T) {
	f := newFake()
	var slept []time.Duration
	s := &Store{DB: f, Table: "t", Sleep: func(d time.Duration) { slept = append(slept, d) }}
	put(t, s, game("1", 1, "a"))
	f.unprocessed = 2
	if _, err := s.Games(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{25 * time.Millisecond, 100 * time.Millisecond}; !reflect.DeepEqual(slept, want) {
		t.Errorf("slept %v, want %v", slept, want)
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.Sleep = func(time.Duration) { cancel() }
	f.unprocessed = 1
	if _, err := s.Games(ctx, "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("err %v, want context.Canceled", err)
	}
}

func TestGamesNone(t *testing.T) {
	f := newFake()
	gs, err := newStore(f).Games(context.Background(), "nobody")
	if err != nil || len(gs) != 0 || len(f.batchSizes) != 0 {
		t.Errorf("games %v, err %v, batches %v", gs, err, f.batchSizes)
	}
}
