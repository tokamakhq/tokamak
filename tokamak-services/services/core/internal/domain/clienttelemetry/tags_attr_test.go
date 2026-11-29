package clienttelemetry

import "testing"

func TestTagsLabelNormalisesTheLauncherList(t *testing.T) {
	if got := tagsLabel("Exp-42;task:pick, bad tag;", 16*65); got != "exp-42,task:pick" {
		t.Fatalf("tagsLabel = %q", got)
	}
	if got := tagsLabel("", 100); got != "" {
		t.Fatalf("empty list = %q", got)
	}
}
