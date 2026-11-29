package chat

import (
	"encoding/json"
	"testing"
)

func TestModelsResponse_DecodesOpenAIShape(t *testing.T) {
	var resp ModelsResponse
	err := json.Unmarshal([]byte(`{"object":"list","data":[{"id":"gpt-x","object":"model","owned_by":"openai","created":1700000000}]}`), &resp)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "gpt-x" || resp.Data[0].Created != 1700000000 || resp.Object != "list" {
		t.Fatalf("unexpected decode: %+v", resp)
	}
}

// The live answer of GET https://api.typesafe.ai/v1/models on 2026-09-23.
func TestModelsResponse_DecodesTypeSafeShape(t *testing.T) {
	body := `{"models":[{"name":"jev-latest","description":"The latest iteration of TypeSafe's System One Model: Jev","release_date":"2026-09-10T18:38:01.391457+00:00"},{"name":"jev-preview","description":"A preview version of ` + "`jev-latest`" + `: should be better in most ways","release_date":"2026-09-10T18:39:06.057655+00:00"}]}`
	var resp ModelsResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Object != "list" || len(resp.Data) != 2 {
		t.Fatalf("want 2 rows in a list, got %+v", resp)
	}
	first := resp.Data[0]
	if first.ID != "jev-latest" || first.Name != "jev-latest" || first.DisplayName != "jev-latest" || first.Object != "model" {
		t.Fatalf("identity fields: %+v", first)
	}
	if first.Created != 1789065481 {
		t.Fatalf("created from release_date = %d", first.Created)
	}
	if first.Raw["id"] != "jev-latest" || first.Raw["description"] == nil || first.Raw["release_date"] == nil {
		t.Fatalf("raw must keep the upstream fields and gain id: %v", first.Raw)
	}
	if resp.Data[1].ID != "jev-preview" {
		t.Fatalf("second row: %+v", resp.Data[1])
	}
}

func TestModelsResponse_EmptyAndUnknownShapesStayEmpty(t *testing.T) {
	for _, body := range []string{`{}`, `{"object":"list","data":[]}`, `{"models":[]}`, `{"models":[{"description":"no name"}]}`, `{"items":[{"id":"x"}]}`} {
		var resp ModelsResponse
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if len(resp.Data) != 0 {
			t.Fatalf("%s: want no rows, got %+v", body, resp.Data)
		}
	}
}
