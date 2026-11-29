package clientsessionsrepo

import (
	"context"
	"fmt"
	"strings"

	"tokamak/core/internal/domain/clientsessions"
)

func (repository *Repository) insightsDistributions(ctx context.Context, where string, base []interface{}, out *clientsessions.Insights) error {
	var lengthCase, promptCase strings.Builder
	lengthCase.WriteString("CASE")
	promptCase.WriteString("CASE")
	arguments := append([]interface{}{}, base...)
	for index, bucket := range clientsessions.LengthBuckets {
		if bucket.MaxSeconds != 0 {
			fmt.Fprintf(&lengthCase, " WHEN active_seconds < ? THEN %d", index)
			arguments = append(arguments, bucket.MaxSeconds)
		}
	}
	for index, bucket := range clientsessions.PromptBuckets {
		if bucket.Max != 0 {
			fmt.Fprintf(&promptCase, " WHEN prompts < ? THEN %d", index)
			arguments = append(arguments, bucket.Max)
		}
	}
	fmt.Fprintf(&lengthCase, " ELSE %d END", len(clientsessions.LengthBuckets)-1)
	fmt.Fprintf(&promptCase, " ELSE %d END", len(clientsessions.PromptBuckets)-1)
	var rows []struct {
		LengthBucket, PromptBucket              int
		Sessions                                int64
		Input, Output, CacheRead, CacheCreation int64
	}
	query := sessCTE(where) + ` SELECT ` + lengthCase.String() + ` AS length_bucket, ` + promptCase.String() + ` AS prompt_bucket,
 COUNT(*) AS sessions, SUM(reported_input_tokens) AS input, SUM(reported_output_tokens) AS output,
 SUM(reported_cache_read_tokens) AS cache_read, SUM(reported_cache_creation_tokens) AS cache_creation
 FROM sess GROUP BY 1, 2`
	if err := repository.db.WithContext(ctx).Raw(query, arguments...).Scan(&rows).Error; err != nil {
		return err
	}
	lengthCounts, promptCounts := map[string]int64{}, map[string]int64{}
	for _, row := range rows {
		lengthCounts[clientsessions.LengthBuckets[row.LengthBucket].Label] += row.Sessions
		promptCounts[clientsessions.PromptBuckets[row.PromptBucket].Label] += row.Sessions
		out.Tokens.Input += row.Input
		out.Tokens.Output += row.Output
		out.Tokens.CacheRead += row.CacheRead
		out.Tokens.CacheCreation += row.CacheCreation
	}
	out.LengthDistribution = clientsessions.CompleteBuckets(lengthCounts, clientsessions.LengthLabels())
	out.PromptsDistribution = clientsessions.CompleteBuckets(promptCounts, clientsessions.PromptLabels())
	return nil
}
