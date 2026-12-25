package client

import (
	"log"
	"maps"
	"strings"

	"github.com/acoinfo/vsoa/internal/subpath"
	"github.com/acoinfo/vsoa/protocol"
)

type subscription struct {
	handler func(*protocol.Message)
}

func (conn *connection) subscription(url string) *subscription {
	if sub := conn.subs[url]; sub != nil {
		return sub
	}
	if sub := conn.subs[subpath.Alternate(url)]; sub != nil {
		return sub
	}
	var match *subscription
	longest := 0
	for route, sub := range conn.subs {
		if len(route) > longest && subpath.Matches(route, url) {
			longest, match = len(route), sub
		}
	}
	return match
}

// Subscribe registers the callback when the server confirms the subscription.
func (c *Client) Subscribe(url string, onPublish func(*protocol.Message)) error {
	url = subpath.Normalize(url)
	if onPublish == nil {
		onPublish = defaultOnPublish
	}
	change := &subscriptionChange{path: url, sub: &subscription{handler: onPublish}}
	call := c.startCall(url, protocol.TypeSubscribe, nil, protocol.NewMessage(), nil, nil, nil, change)
	return (<-call.call.Done).Error
}

// UnSubscribe removes the callback and its slot after a successful reply.
func (c *Client) UnSubscribe(url string) error {
	url = subpath.Normalize(url)
	change := &subscriptionChange{path: url}
	call := c.startCall(url, protocol.TypeUnsubscribe, nil, protocol.NewMessage(), nil, nil, nil, change)
	return (<-call.call.Done).Error
}

type subscriptionChange struct {
	path          string
	sub           *subscription
	finished      bool
	succeeded     bool
	slot          *clientSlot
	alternateSlot *clientSlot
	batch         *subscriptionBatch
}

type subscriptionJournal struct {
	base    map[string]subscriptionView
	paths   []string
	changes []*subscriptionChange
}

type subscriptionPresence uint8

const (
	subscriptionAbsent subscriptionPresence = iota
	subscriptionPresent
	subscriptionUncertain
)

type subscriptionView struct {
	sub      *subscription
	presence subscriptionPresence
	changed  bool
	dropSlot *clientSlot
}

func subscriptionFamily(path string) string {
	return strings.TrimRight(path, "/")
}

// Subscriptions and the two spellings of an unsubscribe are related only
// within their path family. The journal lives until that family's replies drain.
func (c *Client) trackSubscription(conn *connection, change *subscriptionChange) {
	key := subscriptionFamily(change.path)
	if conn.subscriptionChanges == nil {
		conn.subscriptionChanges = make(map[string]*subscriptionJournal)
	}
	journal := conn.subscriptionChanges[key]
	if journal == nil {
		journal = &subscriptionJournal{base: make(map[string]subscriptionView)}
		conn.subscriptionChanges[key] = journal
	}
	alternate := subpath.Alternate(change.path)
	for _, path := range []string{change.path, alternate} {
		if _, known := journal.base[path]; !known {
			view := subscriptionView{sub: conn.subs[path]}
			if view.sub != nil {
				view.presence = subscriptionPresent
			}
			journal.base[path] = view
			journal.paths = append(journal.paths, path)
		}
	}
	if change.sub == nil {
		change.slot, change.alternateSlot = c.slotList[change.path], c.slotList[alternate]
	}
	journal.changes = append(journal.changes, change)
}

func (c *Client) finishSubscription(conn *connection, change *subscriptionChange, succeeded bool) {
	key := subscriptionFamily(change.path)
	journal := conn.subscriptionChanges[key]
	change.finished, change.succeeded = true, succeeded

	// Retire the confirmed prefix. Preview later replies so a confirmed
	// subscribe can receive its first frame while an older reply is in flight.
	for len(journal.changes) != 0 && journal.changes[0].finished {
		head := journal.changes[0]
		head.replay(journal.base)
		journal.changes[0] = nil
		journal.changes = journal.changes[1:]
	}
	visible := journal.base
	if len(journal.changes) != 0 {
		journal.compact()
		visible = maps.Clone(journal.base)
		for _, pending := range journal.changes {
			pending.replay(visible)
		}
		c.retireCertainSubscriptionSlots(journal, visible)
	} else {
		delete(conn.subscriptionChanges, key)
	}
	for path, view := range visible {
		c.deleteSubscriptionSlot(path, view.dropSlot)
		if view.sub == conn.subs[path] && !view.changed {
			continue
		}
		if view.sub == nil {
			delete(conn.subs, path)
			delete(c.SubscribeList, path)
		} else {
			conn.subs[path] = view.sub
			if c.SubscribeList == nil {
				c.SubscribeList = make(map[string]func(*protocol.Message))
			}
			c.SubscribeList[path] = view.sub.handler
		}
	}
}

func (change *subscriptionChange) replay(state map[string]subscriptionView) {
	if change.batch != nil {
		change.batch.replay(state)
		return
	}
	path := change.path
	exact := state[path]
	if change.sub != nil {
		if change.succeeded {
			exact.sub, exact.presence, exact.changed = change.sub, subscriptionPresent, true
			state[path] = exact
		} else if !change.finished && exact.presence == subscriptionAbsent {
			exact.presence = subscriptionUncertain
			state[path] = exact
		}
		return
	}
	alternatePath := subpath.Alternate(path)
	alternate := state[alternatePath]
	if !change.finished {
		if path != alternatePath && exact.presence != subscriptionPresent && alternate.presence == subscriptionPresent {
			alternate.presence = subscriptionUncertain
			state[alternatePath] = alternate
		}
		if exact.presence == subscriptionPresent {
			exact.presence = subscriptionUncertain
			state[path] = exact
		}
		return
	}
	if !change.succeeded {
		return
	}

	// The exact spelling is always absent after a successful unsubscribe.
	// Preserve the alternate callback while the choice of key is uncertain.
	previous := exact.presence
	exact.sub, exact.presence, exact.changed = nil, subscriptionAbsent, true
	switch {
	case path == alternatePath || previous == subscriptionPresent || alternate.presence == subscriptionAbsent:
		if change.slot != nil {
			exact.dropSlot = change.slot
		}
	case previous == subscriptionAbsent:
		if alternate.presence == subscriptionPresent && change.alternateSlot != nil {
			alternate.dropSlot = change.alternateSlot
		}
		alternate.sub, alternate.presence, alternate.changed = nil, subscriptionAbsent, true
		state[alternatePath] = alternate
	default:
		alternate.presence = subscriptionUncertain
		state[alternatePath] = alternate
	}
	state[path] = exact
}

// A confirmed unsubscribe can retire the same slot in every outcome even
// when it is unclear which request removes it. Check the captured identities
// across concrete outcomes before making the confirmation visible.
func (c *Client) retireCertainSubscriptionSlots(journal *subscriptionJournal, visible map[string]subscriptionView) {
	var outcomes map[string]map[string]subscriptionView
	for path, view := range visible {
		slot := c.slotList[path]
		if !view.changed || view.sub != nil || slot == nil || view.dropSlot == slot {
			continue
		}
		if outcomes == nil {
			outcomes = journal.possibleStatesBefore(len(journal.changes), false)
		}
		retired := true
		for _, outcome := range outcomes {
			if outcome[path].dropSlot != slot {
				retired = false
				break
			}
		}
		if retired {
			view.dropSlot = slot
			visible[path] = view
		}
	}
}

func (c *Client) deleteSubscriptionSlot(path string, slot *clientSlot) {
	if slot != nil && c.slotList[path] == slot {
		delete(c.slotList, path)
	}
}

func defaultOnPublish(m *protocol.Message) {
	log.Println("URL:", m.URL, "Param:", m.Param, "Data:", m.Data)
}
