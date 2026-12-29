// sprout-admin is for whoever operates Sprout, run on the machine that holds
// the database. It talks to PostgreSQL directly, so being able to use it means
// already having the database's credentials. Runners are managed here and not
// over HTTP because Sprout has no operator accounts: any web route that added
// a runner would let some workspace owner add a machine that builds
// everybody's code.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/priyanshjhaa/Sprout/backend/internal/database"
	"github.com/priyanshjhaa/Sprout/backend/internal/database/dbgen"
	"github.com/priyanshjhaa/Sprout/backend/internal/runner"
)

const usage = `sprout-admin manages this Sprout installation.

Usage:
  sprout-admin runner add <name>      register a runner and print its token once
  sprout-admin runner list            show runners and when each was last seen
  sprout-admin runner revoke <name>   shut a runner out at once

Environment:
  DATABASE_URL   Sprout's PostgreSQL database
`

var errUsage = errors.New("usage")

// runners is the part of runner.Service the commands need.
type runners interface {
	Add(ctx context.Context, name string) (runner.Runner, string, error)
	List(ctx context.Context) ([]runner.Runner, error)
	Revoke(ctx context.Context, name string) error
}

func main() { os.Exit(realMain()) }

func realMain() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	err := checkUsage(os.Args[1:])
	if err == nil {
		// The error is not printed: it could quote the connection URL.
		pool, openErr := database.Open(ctx, os.Getenv("DATABASE_URL"))
		if openErr != nil {
			fmt.Fprintln(os.Stderr, "sprout-admin: cannot connect to the database; check DATABASE_URL")
			return 1
		}
		defer pool.Close()
		err = run(ctx, os.Args[1:], runner.NewService(runner.NewSQLRepository(dbgen.New(pool))), os.Stdout, os.Stderr)
	}
	switch {
	case errors.Is(err, errUsage):
		fmt.Fprint(os.Stderr, usage)
		return 2
	case err != nil:
		fmt.Fprintln(os.Stderr, "sprout-admin:", err)
		return 1
	}
	return 0
}

func checkUsage(args []string) error {
	if len(args) >= 2 && args[0] == "runner" {
		switch args[1] {
		case "add", "revoke":
			if len(args) == 3 {
				return nil
			}
		case "list":
			if len(args) == 2 {
				return nil
			}
		}
	}
	return errUsage
}

// run writes only a new token to stdout, so it can be redirected straight
// into a private file; everything meant for a person goes to stderr.
func run(ctx context.Context, args []string, service runners, stdout, stderr io.Writer) error {
	if err := checkUsage(args); err != nil {
		return err
	}
	switch args[1] {
	case "add":
		added, token, err := service.Add(ctx, args[2])
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(stdout, token); err != nil {
			return fmt.Errorf("the token could not be written and is lost; run `sprout-admin runner revoke %s` and add it again", added.Name)
		}
		fmt.Fprintf(stderr, "Added runner %s. Its token (ending %s) is shown only this once.\n", added.Name, added.Hint)
	case "revoke":
		if err := service.Revoke(ctx, args[2]); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "Revoked runner %s. Its token no longer works.\n", args[2])
	case "list":
		all, err := service.List(ctx)
		if err != nil {
			return err
		}
		table := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "NAME\tTOKEN\tSTATUS\tADDED\tLAST SEEN")
		for _, item := range all {
			status := "active"
			if item.RevokedAt != nil {
				status = "revoked"
			}
			fmt.Fprintf(table, "%s\t…%s\t%s\t%s\t%s\n", item.Name, item.Hint, status, stamp(&item.CreatedAt), stamp(item.LastSeenAt))
		}
		return table.Flush()
	}
	return nil
}

func stamp(at *time.Time) string {
	if at == nil {
		return "never"
	}
	return at.Local().Format("2006-01-02 15:04")
}
