package tokenusagerepo

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"tokamak/core/internal/domain/clientidentity"
)

func TestHistoricalClientVocabularyMatchesCurrentNormalization(t *testing.T) {
	branches := regexp.MustCompile(`WHEN '([^']+)' THEN '([^']+)'`).FindAllStringSubmatch(clientExpr, -1)
	if len(branches) == 0 {
		t.Fatal("missing client vocabulary")
	}
	for _, branch := range branches {
		if want := clientidentity.Normalize(branch[1]); branch[2] != want {
			t.Errorf("historical client %q maps to %q, want %q", branch[1], branch[2], want)
		}
	}
	for _, removed := range []string{"cline", "cline-cli", "goose", "tokamak-goose"} {
		if strings.Contains(clientExpr, "'"+removed+"'") {
			t.Errorf("removed client %q still has a dedicated historical group", removed)
		}
	}
	if !strings.Contains(clientExpr, "ELSE 'unknown' END") {
		t.Fatal("unknown clients must remain in inference totals")
	}
}

// TestEveryNormalizedAliasHasItsSQLBranch is the reverse direction of the
// test above, which only checks that each SQL branch agrees with Normalize: an
// alias added to clientidentity and forgotten here would pass it, and the Tools
// panel would then group that client's historical rows as unknown. Both checks
// run over the one alias table Normalize itself reads.
func TestEveryNormalizedAliasHasItsSQLBranch(t *testing.T) {
	sql := map[string]string{}
	for _, branch := range regexp.MustCompile(`WHEN '([^']+)' THEN '([^']+)'`).FindAllStringSubmatch(clientExpr, -1) {
		if prior, dup := sql[branch[1]]; dup {
			t.Errorf("client %q has two SQL branches (%q and %q)", branch[1], prior, branch[2])
		}
		sql[branch[1]] = branch[2]
	}
	aliases := clientidentity.Aliases()
	for alias, label := range aliases {
		if got, ok := sql[alias]; !ok {
			t.Errorf("alias %q (-> %q) has no clientExpr branch", alias, label)
		} else if got != clientidentity.Normalize(alias) {
			t.Errorf("clientExpr maps %q to %q, Normalize to %q", alias, got, clientidentity.Normalize(alias))
		}
	}
	for alias := range sql {
		if _, ok := aliases[alias]; !ok {
			t.Errorf("clientExpr branch %q is not a clientidentity alias", alias)
		}
	}
	if sql["jan-agent"] != "jan-agent" || strings.Contains(clientExpr, "'jan'") {
		t.Error("jan-agent must group as itself, and bare jan must stay unknown")
	}
}

// The Tools statements moved into builders; these are the original inline
// statements. Activity is still generated unchanged. Inference was rewritten
// (per-owner fold); its original text survives as legacyToolInferenceSQL, the
// oracle TestToolInferenceMatchesLegacyPostgres compares results against, so
// this pins that oracle to the original and checks the rewrite binds the same
// placeholders once each.
func TestToolInsightsSQLMatchesOriginalStatements(t *testing.T) {
	for _, scope := range []string{"", " AND r.organization_id = ?", " AND r.organization_id = ? AND r.team_id IN ?"} {
		where := "r.created_at>=? AND r.created_at<? AND r.source IN ('proxy','passthrough','image')" + scope
		inference := fmt.Sprintf(`SELECT r.client, GROUPING(r.client) AS is_total, %s
 FROM (SELECT r.*, %s AS client FROM token_usage r WHERE %s) r
 GROUP BY GROUPING SETS ((r.client), ()) ORDER BY requests DESC, client ASC`, legacyInferenceColumns, clientExpr, where)
		if got := legacyToolInferenceSQL(scope); got != inference {
			t.Errorf("legacy inference oracle changed for scope %q:\n%s", scope, got)
		}
		if got, want := strings.Count(toolInferenceSQL(scope), "?"), 2+strings.Count(scope, "?"); got != want {
			t.Errorf("inference SQL binds %d placeholders for scope %q, want %d", got, scope, want)
		}
		activity := `SELECT r.client_name AS client,
 COUNT(*) FILTER (WHERE signal='logs') AS logs,
 COUNT(*) FILTER (WHERE signal='metrics') AS metric_samples,
 COUNT(*) FILTER (WHERE signal='traces') AS spans,
 COUNT(*) FILTER (WHERE signal='traces' AND operation='execute_tool') AS reported_tool_executions,
 COUNT(*) FILTER (WHERE signal='traces' AND operation='execute_tool' AND failed) AS failed_tool_executions
 FROM client_telemetry_events r WHERE r.occurred_at>=? AND r.occurred_at<?` + scope + ` GROUP BY r.client_name ORDER BY r.client_name`
		if got := toolActivitySQL(scope); got != activity {
			t.Errorf("activity SQL changed for scope %q:\n%s", scope, got)
		}
	}
}
