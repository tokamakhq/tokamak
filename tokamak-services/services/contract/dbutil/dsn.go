// Package dbutil provides shared helpers for wiring Postgres connections
// across the Tokamak service binaries (core, auth, billing).
//
// The single mechanism every service uses to scope SQL to a configured
// schema is to inject a `search_path` runtime option into the DSN before
// opening the connection. Once the connection is bound to the target
// schema, unqualified table references resolve correctly without
// per-query schema interpolation. Migration files use the {{SCHEMA}}
// placeholder for explicit schema references (CREATE SCHEMA, DROP SCHEMA,
// SET search_path) and are otherwise schema-agnostic.
//
// # Why this file refuses rather than degrades
//
// The first version of [WithSearchPath] returned the DSN UNCHANGED whenever it
// could not do its job — an empty schema, a DSN it could not parse, a keyword-form
// connection string. Every caller then opened a connection that looked configured
// and was not: unqualified DDL landed in `public`, unqualified reads found the
// wrong rows or none, and the service reported itself healthy throughout. For a
// service whose schema holds customer money that is the worst available failure
// mode, because the symptom appears in the data rather than at the boundary.
//
// So the contract is now: either the returned DSN carries the requested
// `search_path`, or there is an error. There is no third answer, and in
// particular there is no answer that is byte-identical to the input.
package dbutil

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// PgIdentRE matches an unquoted Postgres identifier (letter/underscore then
// letters/digits/underscores). [WithSearchPath] validates the schema against
// it and refuses anything else, so no caller has to remember to.
var PgIdentRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// urlSchemes are the two DSN schemes libpq (and therefore pgx and lib/pq)
// accept in URL form. Anything else with a scheme is a different protocol and
// is refused rather than guessed at.
var urlSchemes = []string{"postgres://", "postgresql://"}

// MaxIdentifierBytes is PostgreSQL's NAMEDATALEN-1: the longest identifier the
// server stores without truncating it.
const MaxIdentifierBytes = 63

// WithSearchPath returns dsn with a Postgres `search_path` runtime option set to
// `"<schema>",public`, or an error.
//
// Both DSN forms are understood, because both are in use across the fleet and the
// earlier URL-only implementation silently passed keyword-form DSNs through
// untouched:
//
//   - URL form: `postgres://user:pass@host:5432/db?sslmode=disable`. The
//     `options` query parameter is added, or merged into if it already exists;
//     every other parameter keeps its position and its original encoding, so a
//     percent-encoded password or an exotic parameter value survives verbatim.
//   - keyword form: `host=db user=u password='p a\'ss' dbname=d`, parsed with
//     libpq's own grammar (single-quoted values, backslash escapes, optional
//     whitespace around `=`). Untouched pairs are re-emitted as their EXACT source
//     text rather than re-serialized, so no quoting decision of the caller's is
//     second-guessed.
//
// A pre-existing `search_path` is REPLACED rather than appended to: the caller
// controls the resolved schema authoritatively, and two `-c search_path=` options
// would leave the answer to whichever the backend applied last.
//
// The schema is validated against [PgIdentRE] and then DOUBLE-QUOTED in the
// option. The quoting is not decoration: `PgIdentRE` admits uppercase, the
// migration runners create the schema quoted (and therefore case-preserving), and
// an unquoted `search_path=Billing_X` is down-folded by the backend to
// `billing_x` — a schema that exists, is migrated, and is invisible to every
// unqualified query.
func WithSearchPath(dsn, schema string) (string, error) {
	if strings.TrimSpace(dsn) == "" {
		return "", errors.New("dbutil: a DSN is required to bind a search_path")
	}
	if !PgIdentRE.MatchString(schema) {
		// Named rather than sanitized. A schema that is not an identifier is a
		// configuration error, and quietly repairing it would bind the connection to
		// a schema nobody configured.
		return "", fmt.Errorf(
			"dbutil: %q is not a Postgres identifier and cannot be a search_path schema", schema)
	}
	if len(schema) > MaxIdentifierBytes {
		// PostgreSQL TRUNCATES an identifier at NAMEDATALEN-1 rather than refusing it,
		// which is the worst of the three possible behaviours here: `CREATE SCHEMA`
		// would silently make a 63-byte schema, this option would silently bind to it,
		// and any check comparing the CONFIGURED name against `pg_namespace.nspname`
		// would disagree forever — billing's readiness probe does exactly that, so the
		// service would migrate successfully and never report ready. Two configured
		// schemas sharing a 63-byte prefix would also collapse onto one. The regex is
		// ASCII-only, so bytes and characters coincide.
		return "", fmt.Errorf(
			"dbutil: schema %q is %d bytes; PostgreSQL truncates identifiers at %d and would "+
				"bind a different schema than the one configured", schema, len(schema), MaxIdentifierBytes)
	}
	option := `-c search_path="` + schema + `",public`

	switch {
	case hasURLScheme(dsn):
		return urlWithOptions(dsn, option)
	case hasAnyScheme(dsn):
		return "", fmt.Errorf(
			"dbutil: %s is not a Postgres DSN scheme; use postgres:// or postgresql://, "+
				"or the keyword form", schemeOf(dsn))
	default:
		return keywordWithOptions(dsn, option)
	}
}

// ── URL form ────────────────────────────────────────────────────────────────

// urlWithOptions rewrites ONLY the `options` query parameter.
//
// It works on the raw query string rather than through url.Values, and that is
// deliberate: url.Values.Encode() sorts the parameters and re-escapes every value,
// so a DSN carrying a parameter this package knows nothing about would come back
// reordered and re-encoded. Here every segment the function does not own is copied
// through byte-for-byte.
func urlWithOptions(dsn, option string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		// The error names the parse failure but NEVER wraps it: a DSN is a
		// credential, and Go's *url.Error embeds the whole input URL — password
		// included — in its Error() string, so %w here would hand the secret to
		// every boot log that prints the failure. Only the inner cause travels,
		// and only after the URL wrapper is stripped.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return "", fmt.Errorf("dbutil: the Postgres URL DSN could not be parsed: %v", uerr.Err) //nolint:errorlint // the URL wrapper is deliberately not wrapped: it embeds the DSN password
		}
		return "", errors.New("dbutil: the Postgres URL DSN could not be parsed")
	}
	if u.Scheme == "" {
		return "", errors.New("dbutil: the Postgres URL DSN has no scheme")
	}

	segments := make([]string, 0, 8)
	replaced := false
	for _, seg := range strings.Split(u.RawQuery, "&") {
		if seg == "" {
			continue
		}
		rawKey, rawVal, hasVal := strings.Cut(seg, "=")
		key, kerr := url.QueryUnescape(rawKey)
		if kerr != nil {
			return "", fmt.Errorf("dbutil: the DSN carries an undecodable query parameter name: %w", kerr)
		}
		if key != "options" {
			segments = append(segments, seg)
			continue
		}
		existing := ""
		if hasVal {
			decoded, verr := url.QueryUnescape(rawVal)
			if verr != nil {
				return "", fmt.Errorf("dbutil: the DSN's options parameter is not decodable: %w", verr)
			}
			existing = decoded
		}
		segments = append(segments, "options="+escapeOption(mergeOptions(existing, option)))
		replaced = true
	}
	if !replaced {
		segments = append(segments, "options="+escapeOption(option))
	}
	u.RawQuery = strings.Join(segments, "&")
	return u.String(), nil
}

// escapeOption percent-encodes an options value with spaces as %20. libpq, and
// pgx since v5.13, read '+' in a URI query literally, so url.QueryEscape's '+'
// for a space would arrive as part of the option name ("+search_path").
func escapeOption(v string) string {
	return strings.ReplaceAll(url.QueryEscape(v), "+", "%20")
}

// ── keyword form ────────────────────────────────────────────────────────────

// keywordPair is one `keyword = value` of a libpq connection string, with the
// EXACT source text it came from.
//
// `raw` is what gets re-emitted for every pair this package does not own. Losing
// it — by re-serializing from the decoded value — would rewrite the caller's
// quoting, and a password like `p a'ss` would come back quoted differently than it
// went in. Equivalent is not the same as unchanged, and a connection string is not
// the place to find out which one libpq agrees with.
type keywordPair struct {
	key   string
	value string
	raw   string
}

// keywordWithOptions adds or merges the `options` keyword of a libpq
// connection string.
//
// A DUPLICATE `options` keyword is not an error: libpq takes the last one, so this
// merges into the last one and leaves the earlier — already dead — pairs alone.
// Rewriting them would change which value wins.
func keywordWithOptions(dsn, option string) (string, error) {
	pairs, err := parseKeywordDSN(dsn)
	if err != nil {
		return "", err
	}
	if len(pairs) == 0 {
		return "", errors.New("dbutil: the DSN is neither a Postgres URL nor a keyword connection string")
	}
	target := -1
	for i, p := range pairs {
		if p.key == "options" {
			target = i
		}
	}
	out := make([]string, 0, len(pairs)+1)
	for i, p := range pairs {
		if i == target {
			out = append(out, "options="+quoteKeywordValue(mergeOptions(p.value, option)))
			continue
		}
		out = append(out, p.raw)
	}
	if target < 0 {
		out = append(out, "options="+quoteKeywordValue(option))
	}
	return strings.Join(out, " "), nil
}

// parseKeywordDSN parses a libpq keyword/value connection string.
//
// The grammar is libpq's `conninfo_parse`: whitespace-separated `keyword = value`
// pairs, optional whitespace around `=`, values either bare (terminated by
// whitespace) or single-quoted, and a backslash inside a value escaping the next
// character in both forms. Anything that does not fit is an ERROR — this function
// is the reason a malformed DSN is reported at the boundary instead of becoming a
// connection bound to `public`.
func parseKeywordDSN(dsn string) ([]keywordPair, error) {
	var (
		pairs []keywordPair
		i     int
		n     = len(dsn)
	)
	for {
		for i < n && isSpace(dsn[i]) {
			i++
		}
		if i >= n {
			return pairs, nil
		}
		start := i
		for i < n && !isSpace(dsn[i]) && dsn[i] != '=' {
			i++
		}
		key := dsn[start:i]
		if key == "" {
			return nil, fmt.Errorf("dbutil: the keyword-form DSN has an empty keyword at offset %d", start)
		}
		for i < n && isSpace(dsn[i]) {
			i++
		}
		if i >= n || dsn[i] != '=' {
			return nil, fmt.Errorf(
				"dbutil: the keyword-form DSN keyword %q has no '=' value; a bare word is not a DSN", key)
		}
		i++
		for i < n && isSpace(dsn[i]) {
			i++
		}
		value, next, verr := parseKeywordValue(dsn, i)
		if verr != nil {
			return nil, verr
		}
		pairs = append(pairs, keywordPair{key: key, value: value, raw: strings.TrimSpace(dsn[start:next])})
		i = next
	}
}

// parseKeywordValue reads one value and returns it decoded plus the offset just
// past it.
func parseKeywordValue(dsn string, i int) (string, int, error) {
	var b strings.Builder
	n := len(dsn)
	if i < n && dsn[i] == '\'' {
		i++
		for {
			if i >= n {
				return "", 0, errors.New(
					"dbutil: the keyword-form DSN has an unterminated quoted value")
			}
			switch dsn[i] {
			case '\\':
				if i+1 >= n {
					return "", 0, errors.New(
						"dbutil: the keyword-form DSN ends in a trailing backslash escape")
				}
				b.WriteByte(dsn[i+1])
				i += 2
			case '\'':
				return b.String(), i + 1, nil
			default:
				b.WriteByte(dsn[i])
				i++
			}
		}
	}
	for i < n && !isSpace(dsn[i]) {
		if dsn[i] == '\\' {
			if i+1 >= n {
				return "", 0, errors.New(
					"dbutil: the keyword-form DSN ends in a trailing backslash escape")
			}
			b.WriteByte(dsn[i+1])
			i += 2
			continue
		}
		b.WriteByte(dsn[i])
		i++
	}
	return b.String(), i, nil
}

// quoteKeywordValue renders a value so libpq reads back exactly what was passed.
//
// The `options` value always contains a space (`-c search_path=…`), so it is
// always quoted in practice; the general form is here because a value that
// contained a quote or a backslash and was emitted bare would truncate the DSN at
// that byte rather than fail.
func quoteKeywordValue(v string) string {
	if v != "" && !strings.ContainsAny(v, " \t\r\n'\\") {
		return v
	}
	var b strings.Builder
	b.WriteByte('\'')
	for i := 0; i < len(v); i++ {
		if v[i] == '\'' || v[i] == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(v[i])
	}
	b.WriteByte('\'')
	return b.String()
}

// ── the options string itself ───────────────────────────────────────────────

// mergeOptions drops any pre-existing `search_path` option and appends ours.
func mergeOptions(existing, option string) string {
	kept := stripSearchPathOption(existing)
	if kept == "" {
		return option
	}
	return kept + " " + option
}

// stripSearchPathOption removes any `-c search_path=…` token from a PostgreSQL
// `options` connection-parameter string while preserving every other `-c
// key=value` it carries.
//
// The tokenizer is BACKSLASH-AWARE because the backend's own splitter is: inside
// `options`, `\ ` is a literal space, so `-c statement_timeout=5000` and
// `-c application_name=my\ app` are one token each and two respectively. Splitting
// on plain whitespace would tear the second one in half and re-emit it as two
// broken options.
func stripSearchPathOption(opts string) string {
	tokens := optionTokens(opts)
	out := make([]string, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		if tokens[i] == "-c" && i+1 < len(tokens) && strings.HasPrefix(tokens[i+1], "search_path=") {
			i++ // skip the value
			continue
		}
		if strings.HasPrefix(tokens[i], "-csearch_path=") {
			continue
		}
		out = append(out, tokens[i])
	}
	return strings.Join(out, " ")
}

// optionTokens splits an `options` value on UNESCAPED whitespace, keeping each
// token's escapes intact so it can be re-emitted verbatim.
func optionTokens(opts string) []string {
	var (
		tokens []string
		cur    strings.Builder
	)
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(opts); i++ {
		switch {
		case opts[i] == '\\' && i+1 < len(opts):
			cur.WriteByte(opts[i])
			cur.WriteByte(opts[i+1])
			i++
		case isSpace(opts[i]):
			flush()
		default:
			cur.WriteByte(opts[i])
		}
	}
	flush()
	return tokens
}

// ── small helpers ───────────────────────────────────────────────────────────

func hasURLScheme(dsn string) bool {
	lower := strings.ToLower(dsn)
	for _, s := range urlSchemes {
		if strings.HasPrefix(lower, s) {
			return true
		}
	}
	return false
}

// hasAnyScheme reports whether the DSN opens with `<scheme>://`, which is how a
// mysql:// or a redis:// DSN gets a named refusal instead of being fed to the
// keyword parser and reported as malformed.
func hasAnyScheme(dsn string) bool { return schemeOf(dsn) != "" }

func schemeOf(dsn string) string {
	idx := strings.Index(dsn, "://")
	if idx <= 0 {
		return ""
	}
	for i := 0; i < idx; i++ {
		c := dsn[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '+', c == '-', c == '.':
		default:
			return ""
		}
	}
	return dsn[:idx]
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\v' || c == '\f'
}
