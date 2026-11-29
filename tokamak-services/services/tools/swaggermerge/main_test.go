package main

import (
	"strings"
	"testing"
)

func TestMergePathsDisjoint(t *testing.T) {
	dst := document{"paths": map[string]any{
		"/v1/chat/completions": map[string]any{"post": map[string]any{"summary": "chat"}},
	}}
	src := document{"paths": map[string]any{
		"/api/agent-delegations/dispatch": map[string]any{"post": map[string]any{"summary": "dispatch"}},
	}}
	if err := mergePaths(dst, src, "ads"); err != nil {
		t.Fatalf("merge: %v", err)
	}
	paths := dst["paths"].(map[string]any)
	if _, ok := paths["/api/agent-delegations/dispatch"]; !ok {
		t.Fatalf("expected merged path to be present")
	}
}

func TestMergePathsCollision(t *testing.T) {
	dst := document{"paths": map[string]any{
		"/v1/x": map[string]any{"get": map[string]any{"summary": "from core"}},
	}}
	src := document{"paths": map[string]any{
		"/v1/x": map[string]any{"get": map[string]any{"summary": "from ads"}},
	}}
	err := mergePaths(dst, src, "ads")
	if err == nil {
		t.Fatalf("expected collision error")
	}
	if !strings.Contains(err.Error(), "collision") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMergePathsDifferentMethodsSamePath(t *testing.T) {
	dst := document{"paths": map[string]any{
		"/v1/x": map[string]any{"get": map[string]any{"summary": "core get"}},
	}}
	src := document{"paths": map[string]any{
		"/v1/x": map[string]any{"post": map[string]any{"summary": "ads post"}},
	}}
	if err := mergePaths(dst, src, "ads"); err != nil {
		t.Fatalf("methods on same path should merge: %v", err)
	}
	got := dst["paths"].(map[string]any)["/v1/x"].(map[string]any)
	if _, ok := got["get"]; !ok {
		t.Fatalf("get missing")
	}
	if _, ok := got["post"]; !ok {
		t.Fatalf("post missing")
	}
}

func TestMergeSchemasIdenticalAllowed(t *testing.T) {
	shared := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{"type": "integer"},
		},
	}
	dst := document{"definitions": map[string]any{"Principal": shared}}
	src := document{"definitions": map[string]any{"Principal": shared}}
	if err := mergeSchemas(dst, src, "auth"); err != nil {
		t.Fatalf("identical schemas should merge: %v", err)
	}
}

func TestMergeSchemasConflict(t *testing.T) {
	dst := document{"definitions": map[string]any{
		"Principal": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}},
	}}
	src := document{"definitions": map[string]any{
		"Principal": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}},
	}}
	err := mergeSchemas(dst, src, "auth")
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("expected conflict, got %v", err)
	}
}

func TestMergePathsSharedInfraSilent(t *testing.T) {
	// Every service declares /healthz; the merger must not error on
	// the dup — first declaration wins.
	dst := document{"paths": map[string]any{
		"/healthz": map[string]any{"get": map[string]any{"summary": "from core"}},
	}}
	src := document{"paths": map[string]any{
		"/healthz": map[string]any{"get": map[string]any{"summary": "from ads"}},
	}}
	if err := mergePaths(dst, src, "ads"); err != nil {
		t.Fatalf("shared infra path /healthz must not collide: %v", err)
	}
	got := dst["paths"].(map[string]any)["/healthz"].(map[string]any)["get"].(map[string]any)["summary"]
	if got != "from core" {
		t.Fatalf("first declaration must win, got %v", got)
	}
}

func TestMergeTagsDeduplicate(t *testing.T) {
	dst := document{"tags": []any{
		map[string]any{"name": "auth"},
	}}
	src := document{"tags": []any{
		map[string]any{"name": "auth"}, // dup
		map[string]any{"name": "ads"},  // new
	}}
	mergeTags(dst, src)
	tags := dst["tags"].([]any)
	if len(tags) != 2 {
		t.Fatalf("expected 2 tags, got %d", len(tags))
	}
}

func TestDescribeDrift(t *testing.T) {
	committed := document{"paths": map[string]any{"/a": map[string]any{"get": map[string]any{}}}, "info": map[string]any{"title": "t"}}
	same := document{"paths": map[string]any{"/a": map[string]any{"get": map[string]any{}}}, "info": map[string]any{"title": "t"}}
	if d := describeDrift(committed, same); d != "" {
		t.Fatalf("equal documents reported drift: %s", d)
	}
	added := document{"paths": map[string]any{"/a": map[string]any{"get": map[string]any{}}, "/v1/systemone": map[string]any{"post": map[string]any{}}}, "info": map[string]any{"title": "t"}}
	if d := describeDrift(committed, added); d != "path /v1/systemone is missing from the committed document" {
		t.Fatalf("missing path not named: %q", d)
	}
	changed := document{"paths": map[string]any{"/a": map[string]any{"post": map[string]any{}}}, "info": map[string]any{"title": "t"}}
	if d := describeDrift(committed, changed); d != "path /a differs" {
		t.Fatalf("changed path not named: %q", d)
	}
	info := document{"paths": map[string]any{"/a": map[string]any{"get": map[string]any{}}}, "info": map[string]any{"title": "other"}}
	if d := describeDrift(committed, info); d != "section \"info\" differs" {
		t.Fatalf("section drift not named: %q", d)
	}
	// A section only the committed file has is named too, not lost in the
	// generic message.
	extra := document{"paths": map[string]any{"/a": map[string]any{"get": map[string]any{}}}, "info": map[string]any{"title": "t"}, "x-legacy": true}
	if d := describeDrift(extra, committed); d != "section \"x-legacy\" differs" {
		t.Fatalf("committed-only section not named: %q", d)
	}
}
