package usagemeta

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"
)

func TestNormalizeTags(t *testing.T) {
	cases := []struct {
		in       []string
		want     []string
		rejected int
	}{
		{nil, nil, 0},
		{[]string{"Exp-42, task:Pick-And-Place"}, []string{"exp-42", "task:pick-and-place"}, 0},
		{[]string{"b", "a", "b , a"}, []string{"a", "b"}, 0},
		{[]string{"ok", "bad tag", "-lead", "", " , "}, []string{"ok"}, 2},
		{[]string{"user@corp.test", "team/robotics", "v1.2_rc"}, []string{"team/robotics", "user@corp.test", "v1.2_rc"}, 0},
		{[]string{string(make([]byte, 65))}, nil, 1},
	}
	for _, c := range cases {
		got, rejected := NormalizeTags(c.in)
		if !reflect.DeepEqual(got, c.want) || rejected != c.rejected {
			t.Errorf("NormalizeTags(%q) = %q,%d want %q,%d", c.in, got, rejected, c.want, c.rejected)
		}
	}
}

func TestNormalizeTagsBoundsCount(t *testing.T) {
	var in []string
	for i := 0; i < 20; i++ {
		in = append(in, fmt.Sprintf("t%02d", i))
	}
	got, rejected := NormalizeTags(in)
	if len(got) != MaxTags || rejected != 4 {
		t.Fatalf("got %d tags, %d rejected; want %d, 4", len(got), rejected, MaxTags)
	}
}

func TestTagsFromHeadersReadsBothSpellingsAndRepeats(t *testing.T) {
	h := http.Header{}
	h.Add(TagHeader, "exp-42")
	h.Add(TagHeader, "task:pick, exp-42")
	h.Add(TagHeaderAlias, "legacy")
	got, rejected := TagsFromHeaders(h)
	want := []string{"exp-42", "legacy", "task:pick"}
	if !reflect.DeepEqual(got, want) || rejected != 0 {
		t.Fatalf("got %q,%d want %q", got, rejected, want)
	}
}

func TestMergeTagsIsAUnion(t *testing.T) {
	got := MergeTags([]string{"exp-42"}, []string{"org:acme", "exp-42"}, nil)
	if !reflect.DeepEqual(got, []string{"exp-42", "org:acme"}) {
		t.Fatalf("got %q", got)
	}
}

// Earlier sets have priority at the bound: a default that sorts before every
// request tag still cannot displace one.
func TestMergeTagsKeepsEarlierSetsAtTheBound(t *testing.T) {
	var request []string
	for i := 0; i < MaxTags-1; i++ {
		request = append(request, fmt.Sprintf("req-%02d", i))
	}
	got := MergeTags(request, []string{"aaa-default", "bbb-default", "req-00"})
	if len(got) != MaxTags {
		t.Fatalf("got %d tags, want %d: %q", len(got), MaxTags, got)
	}
	want := append([]string{"aaa-default"}, request...)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}

	full := append(append([]string{}, request...), "req-15")
	got = MergeTags(full, []string{"aaa-default"})
	if !reflect.DeepEqual(got, full) {
		t.Fatalf("a full request set must survive intact: got %q", got)
	}
}

func TestMergeTagsNormalisesAndSorts(t *testing.T) {
	got := MergeTags([]string{"Zeta, bad tag"}, []string{" Alpha "})
	if !reflect.DeepEqual(got, []string{"alpha", "zeta"}) {
		t.Fatalf("got %q", got)
	}
}
