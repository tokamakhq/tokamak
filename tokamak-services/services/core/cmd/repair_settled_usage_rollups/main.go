package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	_ "github.com/lib/pq"
)

func main() {
	dsn := flag.String("dsn", "", "Postgres DSN (or set REPAIR_DSN)")
	schema := flag.String("schema", "llm_api", "core schema holding token_usage and its rollups")
	from := flag.String("from", "", "RFC3339 start of the window (inclusive); required")
	to := flag.String("to", "", "RFC3339 end of the window (exclusive); default now")
	setRole := flag.String("set-role", "", "SET ROLE before running — the usage-maintenance owner, once the boundary is installed")
	apply := flag.Bool("apply", false, "run repair_settled_usage_rollups; without it the run is a dry run that only lists the shortfall")
	flag.Parse()

	if *dsn == "" {
		*dsn = os.Getenv("REPAIR_DSN")
	}
	if *dsn == "" {
		log.Fatal("either -dsn or REPAIR_DSN is required")
	}
	opts, err := parseWindow(*from, *to, time.Now())
	if err != nil {
		log.Fatal(err)
	}
	opts.Schema, opts.SetRole, opts.Apply = *schema, *setRole, *apply
	if err := opts.Validate(); err != nil {
		log.Fatal(err)
	}

	ctx := context.Background()
	db, err := sql.Open("postgres", *dsn)
	if err != nil {
		log.Fatalf("open: %v", err)
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		log.Fatalf("ping: %v", err)
	}
	report, err := Run(ctx, db, opts)
	if err != nil {
		log.Fatal(err)
	}
	Print(os.Stdout, opts, report)
}

// parseWindow turns the two flags into a half-open window. An empty -to is
// "now", so the ordinary call is "everything since <from>".
func parseWindow(from, to string, now time.Time) (Options, error) {
	var o Options
	if from == "" {
		return o, fmt.Errorf("-from is required (RFC3339)")
	}
	f, err := time.Parse(time.RFC3339, from)
	if err != nil {
		return o, fmt.Errorf("parse -from: %w", err)
	}
	t := now
	if to != "" {
		if t, err = time.Parse(time.RFC3339, to); err != nil {
			return o, fmt.Errorf("parse -to: %w", err)
		}
	}
	o.From, o.To = f.UTC(), t.UTC()
	return o, nil
}
