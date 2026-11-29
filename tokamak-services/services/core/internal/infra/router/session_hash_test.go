package router

import (
	"errors"
	"fmt"
	"testing"

	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/sessionrouting"
)

func replicas(n int) model.EndpointList {
	out := make(model.EndpointList, n)
	for i := range out {
		out[i] = model.Endpoint{URL: fmt.Sprintf("http://vllm-%d:8000/v1", i), Healthy: true}
	}
	return out
}

var keyer = sessionrouting.NewKeyer([]byte("test-secret"))

func sessionKey(i int) sessionrouting.Key { return keyer.Endpoint(9, fmt.Sprintf("session-%d", i)) }

// Every turn of a session reaches the same replica while load is even.
func TestPickKeepsASessionOnOneReplica(t *testing.T) {
	r := NewRoundRobinRouter()
	eps := replicas(4)
	for s := 0; s < 50; s++ {
		first, release, err := r.Pick("prov", eps, sessionKey(s))
		if err != nil {
			t.Fatal(err)
		}
		release()
		for turn := 0; turn < 5; turn++ {
			got, release, _ := r.Pick("prov", eps, sessionKey(s))
			release()
			if got != first {
				t.Fatalf("session %d turn %d moved from %s to %s", s, turn, first, got)
			}
		}
	}
}

// Two replicas of core rank a session's endpoints identically.
func TestPlacementAgreesAcrossProcesses(t *testing.T) {
	a, b := NewRoundRobinRouter(), NewRoundRobinRouter()
	eps := replicas(5)
	for s := 0; s < 50; s++ {
		ua, ra, _ := a.Pick("prov", eps, sessionKey(s))
		ub, rb, _ := b.Pick("prov", eps, sessionKey(s))
		ra()
		rb()
		if ua != ub {
			t.Fatalf("session %d: %s vs %s", s, ua, ub)
		}
	}
}

// Sessions spread over the replicas instead of piling onto one.
func TestPlacementSpreadsSessions(t *testing.T) {
	r := NewRoundRobinRouter()
	eps := replicas(4)
	counts := map[string]int{}
	for s := 0; s < 4000; s++ {
		u, release, _ := r.Pick("prov", eps, sessionKey(s))
		release()
		counts[u]++
	}
	for _, ep := range eps {
		if c := counts[ep.URL]; c < 800 || c > 1200 {
			t.Fatalf("replica %s got %d of 4000 sessions, want about 1000: %v", ep.URL, c, counts)
		}
	}
}

// Removing a replica moves only the sessions it owned (rendezvous property).
func TestRemovingAReplicaMovesOnlyItsSessions(t *testing.T) {
	r := NewRoundRobinRouter()
	eps := replicas(4)
	before := map[int]string{}
	for s := 0; s < 500; s++ {
		u, release, _ := r.Pick("prov", eps, sessionKey(s))
		release()
		before[s] = u
	}
	removed := eps[2].URL
	eps[2].Healthy = false
	for s := 0; s < 500; s++ {
		u, release, _ := r.Pick("prov", eps, sessionKey(s))
		release()
		if before[s] != removed && u != before[s] {
			t.Fatalf("session %d moved from %s to %s although its replica stayed", s, before[s], u)
		}
		if u == removed {
			t.Fatalf("session %d placed on the unhealthy replica", s)
		}
	}
}

// Bounded load: one hot session with many concurrent requests does not pile
// them all onto its replica; each replica stays within the bound.
func TestBoundedLoadSpillsAHotSession(t *testing.T) {
	r := NewRoundRobinRouter()
	eps := replicas(4)
	hot := sessionKey(1)
	preferred := RankEndpoints(hot, []string{eps[0].URL, eps[1].URL, eps[2].URL, eps[3].URL})[0]
	var releases []func()
	for i := 0; i < 40; i++ {
		_, release, err := r.Pick("prov", eps, hot)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
		var total int64
		var max int64
		for _, ep := range eps {
			n := r.InFlight("prov", ep.URL)
			total += n
			if n > max {
				max = n
			}
		}
		if bound := loadBound(total-1, len(eps)); max > bound {
			t.Fatalf("after %d in flight a replica holds %d, over the bound %d", total, max, bound)
		}
	}
	if n := r.InFlight("prov", preferred); n < 10 || n > 13 {
		t.Fatalf("the preferred replica holds %d of 40, want its bounded share (10-13)", n)
	}
	for _, release := range releases {
		release()
		release() // idempotent
	}
	for _, ep := range eps {
		if n := r.InFlight("prov", ep.URL); n != 0 {
			t.Fatalf("%s still counts %d in flight after every release", ep.URL, n)
		}
	}
	// Idle again, the hot session goes back to its preferred replica.
	u, release, _ := r.Pick("prov", eps, hot)
	release()
	if u != preferred {
		t.Fatalf("idle hot session placed on %s, want its preferred %s", u, preferred)
	}
}

// Round-robin forwards count toward the load the bound sees.
func TestRoundRobinCountsInFlight(t *testing.T) {
	r := NewRoundRobinRouter()
	eps := replicas(2)
	u, release, err := r.Pick("prov", eps, sessionrouting.Key{})
	if err != nil {
		t.Fatal(err)
	}
	if r.InFlight("prov", u) != 1 {
		t.Fatal("a round-robin forward is not counted in flight")
	}
	release()
	if r.InFlight("prov", u) != 0 {
		t.Fatal("release did not end the count")
	}
}

func TestPickFallbacksMatchNextEndpoint(t *testing.T) {
	r := NewRoundRobinRouter()
	if _, release, err := r.Pick("p", nil, sessionKey(1)); !errors.Is(err, model.ErrNoEndpoints) {
		t.Fatalf("no endpoints: %v", err)
	} else {
		release()
	}
	one := model.EndpointList{{URL: "http://only/v1"}}
	if u, release, err := r.Pick("p", one, sessionKey(1)); err != nil || u != "http://only/v1" {
		t.Fatalf("one endpoint: %q %v", u, err)
	} else {
		release()
	}
	down := model.EndpointList{{URL: "http://a/v1"}, {URL: "http://b/v1"}}
	if u, release, err := r.Pick("p", down, sessionKey(1)); !errors.Is(err, model.ErrNoHealthyEndpoints) || u != "http://a/v1" {
		t.Fatalf("no healthy endpoint: %q %v", u, err)
	} else {
		release()
	}
	oneHealthy := model.EndpointList{{URL: "http://a/v1"}, {URL: "http://b/v1", Healthy: true}}
	if u, release, err := r.Pick("p", oneHealthy, sessionKey(1)); err != nil || u != "http://b/v1" {
		t.Fatalf("one healthy: %q %v", u, err)
	} else {
		release()
	}
}

// Placement is per provider: one provider's load does not bound another's.
func TestLoadIsPerProvider(t *testing.T) {
	r := NewRoundRobinRouter()
	eps := replicas(2)
	_, release, _ := r.Pick("a", eps, sessionKey(3))
	defer release()
	for _, ep := range eps {
		if r.InFlight("b", ep.URL) != 0 {
			t.Fatal("provider a's forward counted against provider b")
		}
	}
}
