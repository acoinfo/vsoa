package client

import (
	"maps"
	"math/rand"
	"testing"
)

func TestSubscriptionJournalFoldsAcknowledgedCalls(t *testing.T) {
	c := NewClient(Option{})
	conn := &connection{subs: make(map[string]*subscription)}
	original := &subscription{handler: c.NoopPublish}
	conn.subs["/topic"] = original
	held := &subscriptionChange{path: "/topic/", sub: &subscription{handler: c.NoopPublish}}
	c.trackSubscription(conn, held)

	// New replies keep arriving while an older reply is withheld.
	for range 100 {
		for _, change := range []*subscriptionChange{
			{path: "/topic/"},
			{path: "/topic", sub: &subscription{handler: c.NoopPublish}},
			{path: "/topic/", sub: &subscription{handler: c.NoopPublish}},
			{path: "/topic"},
		} {
			c.trackSubscription(conn, change)
			c.finishSubscription(conn, change, true)
		}
	}
	change := &subscriptionChange{path: "/topic", sub: &subscription{handler: c.NoopPublish}}
	newest := change.sub
	c.trackSubscription(conn, change)
	c.finishSubscription(conn, change, true)

	journal := conn.subscriptionChanges["/topic"]
	if n := len(journal.changes); n != 2 {
		t.Fatalf("one pending reply should retain one folded run, got %d entries", n)
	}
	if conn.subs["/topic"] != newest {
		t.Fatal("the latest callback must already be active")
	}
	c.finishSubscription(conn, held, true)
	if len(conn.subscriptionChanges) != 0 || conn.subs["/topic"] != newest {
		t.Fatal("late success changed the current callback or left a completed journal")
	}
}

func TestSubscriptionJournalMatchesOrderedSuccessfulRequests(t *testing.T) {
	random := rand.New(rand.NewSource(17))
	paths := []string{"/topic", "/topic/"}
	for trial := range 1024 {
		c := NewClient(Option{})
		conn := &connection{subs: make(map[string]*subscription)}
		for _, path := range paths {
			if random.Intn(2) != 0 {
				conn.subs[path] = &subscription{handler: c.NoopPublish}
				if err := c.Slot(path, nil); err != nil {
					t.Fatal(err)
				}
			}
		}
		want := maps.Clone(conn.subs)
		wantSlots := maps.Clone(c.slotList)
		changes := make([]*subscriptionChange, 8)
		succeeded := make([]bool, len(changes))
		for i := range changes {
			path := paths[random.Intn(len(paths))]
			operation := &subscriptionChange{path: path}
			if random.Intn(2) != 0 {
				operation.sub = &subscription{handler: c.NoopPublish}
			}
			c.trackSubscription(conn, operation)
			changes[i], succeeded[i] = operation, random.Intn(4) != 0
			if !succeeded[i] {
				continue
			}
			if operation.sub != nil {
				want[path] = operation.sub
			} else {
				alternate := paths[0]
				if path == alternate {
					alternate = paths[1]
				}
				if want[path] == nil && want[alternate] != nil {
					path = alternate
				}
				delete(want, path)
				delete(wantSlots, path)
			}
		}
		for _, i := range random.Perm(len(changes)) {
			c.finishSubscription(conn, changes[i], succeeded[i])
		}
		if len(conn.subscriptionChanges) != 0 || !maps.Equal(want, conn.subs) || !maps.Equal(wantSlots, c.slotList) {
			t.Fatalf("trial %d: final callbacks or slots did not match the ordered successes", trial)
		}
	}
}
