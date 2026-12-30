// Command forget lists everything membership-service holds about one person,
// and deletes it only with -delete (oh8o9.3.3; 521-architect
// delete-my-data.md).
//
//	AWS_PROFILE=521-Staging-Admin AWS_REGION=us-east-2 go run ./cmd/forget -table membership-service-staging -sub <sub>
//	AWS_PROFILE=521-Staging-Admin AWS_REGION=us-east-2 go run ./cmd/forget -table membership-service-staging -sub <sub> -delete
//
// The list goes to stdout as JSON and is the person's copy of their data, so
// it leaves out other people's characters. stderr gets the sub and counts.
//
// -delete removes the games they run for everyone in them. Delete the person
// in Let's Roll first: it resends the games they only play in without them,
// and this refuses while one still names them. Its daily resend would also
// put back any game it still has. In production, each -delete needs Devon's
// yes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/521studios/membership-service/internal/store"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

func main() {
	log.SetFlags(0)
	opts, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	awsCfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("aws config: %v", err)
	}
	s := &store.Store{DB: dynamodb.NewFromConfig(awsCfg), Table: opts.table}
	if err := run(ctx, s, opts, os.Stdout, os.Stderr); err != nil {
		log.Fatal(err)
	}
}

type options struct {
	table, sub string
	del        bool
}

func parseArgs(args []string) (options, error) {
	var o options
	fs := flag.NewFlagSet("forget", flag.ContinueOnError)
	fs.StringVar(&o.table, "table", "", "DynamoDB table, membership-service-<env>")
	fs.StringVar(&o.sub, "sub", "", "the person's sub")
	fs.BoolVar(&o.del, "delete", false, "delete (default only lists)")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if o.table == "" || o.sub == "" {
		return options{}, errors.New("-table and -sub are required")
	}
	// "-sub X true -delete" would otherwise drop -delete without a word.
	if fs.NArg() > 0 {
		return options{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return o, nil
}

func run(ctx context.Context, s *store.Store, o options, stdout, stderr io.Writer) error {
	p, err := s.Person(ctx, o.sub)
	if err != nil {
		return err
	}
	verb := "found"
	if o.del {
		if n, err := s.Forget(ctx, p); err != nil {
			return fmt.Errorf("sub %s on %s: stopped after deleting %d of %d games they run: %w", p.Sub, o.table, n, len(p.Runs), err)
		}
		verb = "deleted"
	} else {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(listing(p)); err != nil {
			return err
		}
	}
	profiles := 0
	if p.Profile != nil {
		profiles = 1
	}
	_, err = fmt.Fprintf(stderr, "sub %s on %s: %s profiles=%d games_run=%d games_played=%d user_rows=%d\n",
		p.Sub, o.table, verb, profiles, len(p.Runs), len(p.Plays), p.Rows)
	return err
}

type personJSON struct {
	Sub     string       `json:"sub"`
	Profile *profileJSON `json:"profile"`
	Games   []gameJSON   `json:"games"`
}

type profileJSON struct {
	Username string `json:"username"`
	UserID   *int64 `json:"user_id"`
}

type gameJSON struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Role       string            `json:"role"`
	ArchivedAt *string           `json:"archived_at"`
	Characters []store.Character `json:"characters"` // only the person's own
}

func listing(p store.Person) personJSON {
	out := personJSON{Sub: p.Sub, Games: []gameJSON{}}
	if p.Profile != nil {
		out.Profile = &profileJSON{Username: p.Profile.Username, UserID: p.Profile.UserID}
	}
	add := func(role string, games []store.Game) {
		for _, g := range games {
			gj := gameJSON{ID: g.ID, Name: g.Name, Role: role, ArchivedAt: g.ArchivedAt, Characters: []store.Character{}}
			for _, c := range g.Characters {
				if c.OwnerSub == p.Sub {
					gj.Characters = append(gj.Characters, c)
				}
			}
			out.Games = append(out.Games, gj)
		}
	}
	add("gm", p.Runs)
	add("player", p.Plays)
	return out
}
