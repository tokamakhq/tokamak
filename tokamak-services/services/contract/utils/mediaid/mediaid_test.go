package mediaid

import (
	"sync"
	"testing"
)

func TestConcurrentIDsAreUniqueAndValid(t *testing.T) {
	identifiers := make(chan string, 256)
	var workers sync.WaitGroup
	for attempt := 0; attempt < cap(identifiers); attempt++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			identifiers <- New()
		}()
	}
	workers.Wait()
	close(identifiers)
	seen := make(map[string]bool)
	for identifier := range identifiers {
		if seen[identifier] || !IsValid(identifier) {
			t.Fatalf("invalid or duplicate ID %q", identifier)
		}
		seen[identifier] = true
	}
}
