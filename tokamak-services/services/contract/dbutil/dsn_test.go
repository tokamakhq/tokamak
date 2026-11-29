package dbutil

import (
	"net/url"
	"strings"
	"testing"
)

// WithSearchPath's contract has exactly two outcomes — a DSN carrying the
// requested search_path, or an error — and the assertion this file makes most
// often is the one the earlier implementation failed: the answer is NEVER the
// input unchanged.

func TestWithSearchPathURLForm(t *testing.T) {
	cases := []struct {
		name   string
		dsn    string
		schema string
		want   string
	}{
		{
			name: "fresh DSN gets search_path appended",
			dsn:  "postgres://u:p@h:5432/d", schema: "llm_api",
			want: "postgres://u:p@h:5432/d?options=-c%20search_path%3D%22llm_api%22%2Cpublic",
		},
		{
			name: "postgresql:// scheme also works",
			dsn:  "postgresql://u:p@h:5432/d", schema: "llm_api",
			want: "postgresql://u:p@h:5432/d?options=-c%20search_path%3D%22llm_api%22%2Cpublic",
		},
		{
			name: "existing unrelated option preserved",
			dsn:  "postgres://u:p@h:5432/d?options=-c+statement_timeout%3D5000", schema: "llm_api",
			want: "postgres://u:p@h:5432/d?options=-c%20statement_timeout%3D5000%20-c%20search_path%3D%22llm_api%22%2Cpublic",
		},
		{
			name:   "existing search_path is replaced not duplicated",
			dsn:    "postgres://u:p@h:5432/d?options=-c+search_path%3Dpublic+-c+statement_timeout%3D5000",
			schema: "tokamak_core",
			want:   "postgres://u:p@h:5432/d?options=-c%20statement_timeout%3D5000%20-c%20search_path%3D%22tokamak_core%22%2Cpublic",
		},
		{
			name: "compact -csearch_path= form is stripped",
			dsn:  "postgres://u:p@h:5432/d?options=-csearch_path%3Dold+-c+work_mem%3D64MB", schema: "tokamak_core",
			want: "postgres://u:p@h:5432/d?options=-c%20work_mem%3D64MB%20-c%20search_path%3D%22tokamak_core%22%2Cpublic",
		},
		{
			// ORDER AND ENCODING PRESERVED. url.Values.Encode() would sort these
			// alphabetically and re-escape every value; the rewrite touches only the
			// `options` segment, so an unrelated parameter comes back byte-identical
			// and in its original position.
			name: "sslmode and other query params keep their position",
			dsn:  "postgres://u:p@h:5432/d?sslmode=disable", schema: "llm_api",
			want: "postgres://u:p@h:5432/d?sslmode=disable&options=-c%20search_path%3D%22llm_api%22%2Cpublic",
		},
		{
			name:   "a percent-encoded password survives",
			dsn:    "postgres://u:p%40ss%2Fword@h:5432/d?sslmode=require&connect_timeout=3",
			schema: "tokamak_billing",
			want: "postgres://u:p%40ss%2Fword@h:5432/d?sslmode=require&connect_timeout=3" +
				"&options=-c%20search_path%3D%22tokamak_billing%22%2Cpublic",
		},
		{
			// An escaped space inside an option value is one token to the backend's
			// own splitter, so it must be one token here too. Splitting on plain
			// whitespace would re-emit `my\ app` as two broken options.
			name:   "an option value carrying an escaped space stays one token",
			dsn:    `postgres://h/d?options=-c+application_name%3Dmy%5C+app+-c+search_path%3Dold`,
			schema: "llm_api",
			want:   `postgres://h/d?options=-c%20application_name%3Dmy%5C%20app%20-c%20search_path%3D%22llm_api%22%2Cpublic`,
		},
		{
			name: "an empty options parameter is replaced rather than joined to",
			dsn:  "postgres://h/d?options=", schema: "llm_api",
			want: "postgres://h/d?options=-c%20search_path%3D%22llm_api%22%2Cpublic",
		},
		{
			// url.URL.String() normalizes the scheme to lower case, which is
			// semantically identical for libpq and pgx alike.
			name: "the scheme is matched case-insensitively",
			dsn:  "POSTGRES://h/d", schema: "llm_api",
			want: "postgres://h/d?options=-c%20search_path%3D%22llm_api%22%2Cpublic",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := WithSearchPath(tc.dsn, tc.schema)
			if err != nil {
				t.Fatalf("WithSearchPath(%s, %s): %v", tc.dsn, tc.schema, err)
			}
			if got != tc.want {
				t.Fatalf("WithSearchPath:\n  dsn:    %s\n  schema: %s\n  got:    %s\n  want:   %s",
					tc.dsn, tc.schema, got, tc.want)
			}
			if got == tc.dsn {
				t.Fatal("the answer is the input unchanged, which is the defect this contract forbids")
			}
		})
	}
}

// TestWithSearchPathKeywordForm is the whole reason the signature changed. Every
// DSN here was returned UNTOUCHED by the previous implementation — reported as a
// success, and bound to nothing.
func TestWithSearchPathKeywordForm(t *testing.T) {
	cases := []struct {
		name   string
		dsn    string
		schema string
		want   string
	}{
		{
			name: "plain keyword DSN",
			dsn:  "host=db user=u password=p dbname=d", schema: "llm_api",
			want: `host=db user=u password=p dbname=d options='-c search_path="llm_api",public'`,
		},
		{
			// The password's quoting, its embedded space and its escaped quote are
			// re-emitted from the SOURCE text rather than re-serialized, so a caller's
			// own quoting choice is never second-guessed.
			name: "a quoted value with a space and an escaped quote is preserved verbatim",
			dsn:  `host=db user=u password='p a\'ss' dbname=d`, schema: "tokamak_auth",
			want: `host=db user=u password='p a\'ss' dbname=d options='-c search_path="tokamak_auth",public'`,
		},
		{
			name: "whitespace around = is preserved",
			dsn:  "host = db  dbname =d", schema: "llm_api",
			want: `host = db dbname =d options='-c search_path="llm_api",public'`,
		},
		{
			name: "an existing options keyword is merged into, not appended after",
			dsn:  `host=db options='-c statement_timeout=5000'`, schema: "llm_api",
			want: `host=db options='-c statement_timeout=5000 -c search_path="llm_api",public'`,
		},
		{
			name: "an existing search_path inside options is replaced",
			dsn:  `host=db options='-c search_path=old -c work_mem=64MB'`, schema: "tokamak_billing",
			want: `host=db options='-c work_mem=64MB -c search_path="tokamak_billing",public'`,
		},
		{
			// libpq takes the LAST options keyword, so that is the one merged into.
			// Rewriting the earlier (already dead) one would change which value wins.
			name: "with a duplicate options keyword the last one is the one merged",
			dsn:  `host=db options='-c work_mem=64MB' options='-c search_path=old'`, schema: "llm_api",
			want: `host=db options='-c work_mem=64MB' options='-c search_path="llm_api",public'`,
		},
		{
			name: "a backslash-escaped space in a bare value round-trips",
			dsn:  `host=db application_name=my\ app`, schema: "llm_api",
			want: `host=db application_name=my\ app options='-c search_path="llm_api",public'`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := WithSearchPath(tc.dsn, tc.schema)
			if err != nil {
				t.Fatalf("WithSearchPath(%s, %s): %v", tc.dsn, tc.schema, err)
			}
			if got != tc.want {
				t.Fatalf("WithSearchPath:\n  dsn:    %s\n  schema: %s\n  got:    %s\n  want:   %s",
					tc.dsn, tc.schema, got, tc.want)
			}
		})
	}
}

// TestWithSearchPathRefuses pins the refusals. Each of these used to be a
// SUCCESS returning the DSN unchanged, which is the shape that put unqualified
// DDL into `public` while the boot log said nothing.
func TestWithSearchPathRefuses(t *testing.T) {
	cases := []struct {
		name, dsn, schema, wantSubstring string
	}{
		{"empty DSN", "", "llm_api", "a DSN is required"},
		{"blank DSN", "   ", "llm_api", "a DSN is required"},
		{"empty schema", "postgres://h/d", "", "not a Postgres identifier"},
		{"blank schema", "postgres://h/d", " ", "not a Postgres identifier"},
		{"schema with a leading digit", "postgres://h/d", "1bad", "not a Postgres identifier"},
		{"schema with a dash", "postgres://h/d", "has-dash", "not a Postgres identifier"},
		{"schema with a space", "postgres://h/d", "has space", "not a Postgres identifier"},
		{"schema carrying SQL", "postgres://h/d", "public; DROP SCHEMA llm_api CASCADE", "not a Postgres identifier"},
		{"schema already quoted", "postgres://h/d", `"quoted"`, "not a Postgres identifier"},
		{"schema with a comma", "postgres://h/d", "a,b", "not a Postgres identifier"},
		{"schema with a non-ASCII letter", "postgres://h/d", "ümlaut", "not a Postgres identifier"},
		{"a schema longer than NAMEDATALEN-1", "postgres://h/d", strings.Repeat("s", 64), "truncates identifiers"},
		{"a different protocol", "mysql://u:p@h/d", "llm_api", "not a Postgres DSN scheme"},
		{"a bare word", "not-a-dsn", "llm_api", "has no '=' value"},
		{"a keyword with no value", "host=db dbname", "llm_api", "has no '=' value"},
		{"an unterminated quoted value", "host=db password='oops", "llm_api", "unterminated quoted value"},
		{"a trailing backslash", `host=db password=oops\`, "llm_api", "trailing backslash"},
		{"an undecodable options parameter", "postgres://h/d?options=%zz", "llm_api", "not decodable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := WithSearchPath(tc.dsn, tc.schema)
			if err == nil {
				t.Fatalf("expected a refusal, got %q", got)
			}
			if got != "" {
				t.Fatalf("a refusal must return no DSN, got %q", got)
			}
			if !strings.Contains(err.Error(), tc.wantSubstring) {
				t.Fatalf("error %q should mention %q", err, tc.wantSubstring)
			}
		})
	}
}

// TestWithSearchPathNeverLeaksTheDSN: the error text is read by whatever logs a
// boot failure, and a DSN is a credential.
func TestWithSearchPathNeverLeaksTheDSN(t *testing.T) {
	const secret = "sup3rs3cret"
	_, err := WithSearchPath("host=db password="+secret+" dbname", "llm_api")
	if err == nil {
		t.Fatal("expected a refusal")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("the refusal quotes the DSN's password: %v", err)
	}
}

func TestStripSearchPathOption(t *testing.T) {
	cases := []struct {
		in, out string
	}{
		{"", ""},
		{"-c statement_timeout=5000", "-c statement_timeout=5000"},
		{"-c search_path=foo", ""},
		{"-c search_path=foo,public -c work_mem=64MB", "-c work_mem=64MB"},
		{"-c work_mem=64MB -c search_path=foo,public", "-c work_mem=64MB"},
		{"-csearch_path=foo", ""},
		{"-c statement_timeout=5000 -csearch_path=foo -c work_mem=64MB", "-c statement_timeout=5000 -c work_mem=64MB"},
		{`-c search_path="Mixed_Case",public`, ""},
		{`-c application_name=my\ app -c search_path=foo`, `-c application_name=my\ app`},
		{"   -c   work_mem=64MB   ", "-c work_mem=64MB"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got := stripSearchPathOption(tc.in)
			if got != tc.out {
				t.Fatalf("stripSearchPathOption(%q) = %q, want %q", tc.in, got, tc.out)
			}
		})
	}
}

func TestPgIdentRE(t *testing.T) {
	good := []string{"llm_api", "tokamak_core", "_x", "a", "A1", "snake_case_with_digits_9"}
	bad := []string{"", "1leading_digit", "has-dash", "has space", "drop;table", "ümlaut", `"quoted"`}
	for _, s := range good {
		if !PgIdentRE.MatchString(s) {
			t.Errorf("PgIdentRE rejected valid identifier %q", s)
		}
	}
	for _, s := range bad {
		if PgIdentRE.MatchString(s) {
			t.Errorf("PgIdentRE accepted invalid identifier %q", s)
		}
	}
}

// TestMixedCaseSchemaIsQuoted is the reason the option double-quotes the
// identifier at all.
//
// PgIdentRE admits uppercase and the migration runners create the schema quoted
// (case-preserving), so an unquoted `search_path=Billing_X` is down-folded by the
// backend to `billing_x` — a schema that exists, is fully migrated, and is
// invisible to every unqualified query in the process.
// TestLongestAllowedSchemaIsAccepted is the boundary the refusal above pins from
// the other side: 63 bytes is the longest identifier PostgreSQL keeps intact, so it
// must be allowed rather than rejected off-by-one.
func TestLongestAllowedSchemaIsAccepted(t *testing.T) {
	schema := strings.Repeat("s", MaxIdentifierBytes)
	got, err := WithSearchPath("postgres://h/d", schema)
	if err != nil {
		t.Fatalf("a %d-byte schema must be accepted: %v", MaxIdentifierBytes, err)
	}
	if !strings.Contains(got, strings.ReplaceAll(url.QueryEscape(`search_path="`+schema+`",public`), "+", "%20")) {
		t.Fatalf("the 63-byte schema did not reach the option: %s", got)
	}
}

func TestMixedCaseSchemaIsQuoted(t *testing.T) {
	got, err := WithSearchPath("host=db", "Billing_X")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, `search_path="Billing_X",public`) {
		t.Fatalf("the schema must be quoted case-preservingly: %s", got)
	}
}

// TestMalformedURLDSNDoesNotDiscloseCredentials pins the sanitized error: Go's
// *url.Error embeds the whole input URL — password included — in its Error()
// string, and a DSN is a credential. The parse failure may travel; the DSN may
// not.
func TestMalformedURLDSNDoesNotDiscloseCredentials(t *testing.T) {
	const sentinel = "S3CR3T-b4b-sentinel"
	_, err := WithSearchPath("postgres://user:"+sentinel+"@[bad::url/db", "billing")
	if err == nil {
		t.Fatal("a malformed URL DSN must be refused")
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatalf("the error discloses the DSN's password: %v", err)
	}
}
