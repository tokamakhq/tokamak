package clientsessionsrepo

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

func TestInsightsOrganizationAndBucketsPostgres(test *testing.T) {
	db := sessionsTestDB(test)
	for _, statement := range []string{
		`INSERT INTO organizations(id, public_id, name, slug) VALUES (910001,'org_one','One','one'),(910002,'org_two','Two','two')`,
		`INSERT INTO users(id,issuer,subject,email,name) VALUES (920001,'test','shared','shared@example.invalid','Shared')`,
	} {
		if err := db.Exec(statement).Error; err != nil {
			test.Fatal(err)
		}
	}
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	lengths := []float64{0, 59.999, 60, 299.999, 300, 1799.999, 1800, 7199.999, 7200, 28799.999, 28800, 90000}
	prompts := []int64{0, 0, 1, 2, 3, 5, 6, 10, 11, 30, 31, 100}
	lengthCounts, promptCounts := map[string]int64{}, map[string]int64{}
	for index, seconds := range lengths {
		if err := db.Exec(`INSERT INTO client_sessions
 (id, organization_id, user_id, client_name, session_id, started_at, last_seen_at, active_seconds, prompts)
 VALUES (?,910001,920001,'claude-code',?,?,?, ?,?)`, fmt.Sprintf("%064d", index+1), fmt.Sprintf("shared-%d", index), start, start.Add(time.Hour), seconds, prompts[index]).Error; err != nil {
			test.Fatal(err)
		}
		lengthCounts[clientsessions.BucketLength(seconds)]++
		promptCounts[clientsessions.BucketPrompts(prompts[index])]++
	}
	if err := db.Exec(`INSERT INTO client_sessions
 (id, organization_id, user_id, client_name, session_id, started_at, last_seen_at)
 VALUES (?,910002,920001,'claude-code','shared-0',?,?)`, fmt.Sprintf("%064d", 100), start, start.Add(time.Hour)).Error; err != nil {
		test.Fatal(err)
	}
	for index, organization := range []uint{910001, 910002} {
		for kindIndex, kind := range []string{"api_request", "tool_result", "api_error", "api_retries_exhausted", "api_refusal", "compaction", "subagent_completed", "skill_activated"} {
			if err := db.Exec(`INSERT INTO client_telemetry_events
 (id, organization_id, user_id, signal, client_name, name, operation, model, occurred_at, session_id, kind, attrs)
 VALUES (?, ?, 920001, 'logs', 'claude-code', ?, 'chat', ?, ?, 'shared-0', ?, jsonb_build_object('tool_name', ?::text))`,
				fmt.Sprintf("%064d", index*100+kindIndex+1), organization, "claude_code."+kind, fmt.Sprintf("model-%d", organization), start, kind, fmt.Sprintf("tool-%d", organization)).Error; err != nil {
				test.Fatal(err)
			}
		}
	}
	organization := uint(910001)
	query := tokenusage.AnalyticsQuery{Scope: tokenusage.AnalyticsScope{OrganizationID: &organization}, StartDate: start.Add(30 * time.Minute), EndDate: start.Add(2 * time.Hour)}
	result, err := NewRepository(db).Insights(context.Background(), query)
	if err != nil {
		test.Fatal(err)
	}
	if !reflect.DeepEqual(result.ByModel, []clientsessions.KeyCount{{Key: "model-910001", Count: 1}}) || !reflect.DeepEqual(result.ByTool, []clientsessions.KeyCount{{Key: "tool-910001", Count: 1}}) {
		test.Errorf("cross-org events: models=%+v tools=%+v", result.ByModel, result.ByTool)
	}
	if result.Reliability.APIErrors != 1 || result.Reliability.RetriesExhausted != 1 || result.Reliability.Refusals != 1 || result.Reliability.Compactions != 1 || result.Reliability.SubagentsCompleted != 1 || result.Reliability.SkillActivations != 1 {
		test.Errorf("cross-org reliability: %+v", result.Reliability)
	}
	if !reflect.DeepEqual(result.LengthDistribution, clientsessions.CompleteBuckets(lengthCounts, clientsessions.LengthLabels())) || !reflect.DeepEqual(result.PromptsDistribution, clientsessions.CompleteBuckets(promptCounts, clientsessions.PromptLabels())) {
		test.Errorf("bucket boundaries: lengths=%+v prompts=%+v", result.LengthDistribution, result.PromptsDistribution)
	}
	query.StartDate = start.Add(24 * time.Hour)
	query.EndDate = query.StartDate.Add(time.Hour)
	empty, err := NewRepository(db).Insights(context.Background(), query)
	if err != nil {
		test.Fatal(err)
	}
	if !reflect.DeepEqual(empty.LengthDistribution, clientsessions.CompleteBuckets(nil, clientsessions.LengthLabels())) || !reflect.DeepEqual(empty.PromptsDistribution, clientsessions.CompleteBuckets(nil, clientsessions.PromptLabels())) {
		test.Errorf("empty bucket contract: %+v", empty)
	}
}
