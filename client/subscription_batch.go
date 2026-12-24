package client

import (
	"maps"
	"slices"
)

// A settled run has no outstanding callers. Its effects depend only on the
// presence of the related spellings at the start of the run. Folding it into
// a table keeps one run per gap between unanswered requests, even if a peer
// keeps replying to newer requests while withholding one older reply.
type subscriptionBatch struct {
	paths   []string
	effects map[string]map[string]subscriptionView
}

func subscriptionPresenceKey(paths []string, state map[string]subscriptionView) string {
	key := make([]byte, len(paths))
	for i, path := range paths {
		key[i] = byte(state[path].presence)
	}
	return string(key)
}

func (batch *subscriptionBatch) replay(state map[string]subscriptionView) {
	for path, effect := range batch.effects[subscriptionPresenceKey(batch.paths, state)] {
		view := state[path]
		view.presence = effect.presence
		if effect.changed {
			view.sub, view.changed = effect.sub, true
		}
		if effect.dropSlot != nil {
			view.dropSlot = effect.dropSlot
		}
		state[path] = view
	}
}

func (journal *subscriptionJournal) compact() {
	for first := 0; first+1 < len(journal.changes); first++ {
		if !journal.changes[first].finished || !journal.changes[first+1].finished {
			continue
		}
		last := first + 2
		for last < len(journal.changes) && journal.changes[last].finished {
			last++
		}
		batch := &subscriptionBatch{
			paths:   slices.Clone(journal.paths),
			effects: make(map[string]map[string]subscriptionView),
		}
		for key, state := range journal.possibleStatesBefore(first, true) {
			for _, change := range journal.changes[first:last] {
				change.replay(state)
			}
			batch.effects[key] = state
		}
		journal.changes[first] = &subscriptionChange{finished: true, batch: batch}
		journal.changes = slices.Delete(journal.changes, first+1, last)
	}
}

// An unanswered operation can succeed or fail. When building a batch, also
// retain preview states for replies that are still outstanding at replay time.
func (journal *subscriptionJournal) possibleStatesBefore(index int, includePreview bool) map[string]map[string]subscriptionView {
	states := make(map[string]map[string]subscriptionView)
	rememberSubscriptionState(states, journal.paths, maps.Clone(journal.base), includePreview)
	for _, change := range journal.changes[:index] {
		next := make(map[string]map[string]subscriptionView)
		for _, state := range states {
			if !change.finished {
				accepted := *change
				accepted.finished, accepted.succeeded = true, true
				resolved := maps.Clone(state)
				accepted.replay(resolved)
				rememberSubscriptionState(next, journal.paths, resolved, includePreview)
				if !includePreview {
					rememberSubscriptionState(next, journal.paths, state, includePreview)
					continue
				}
				rememberSubscriptionState(next, journal.paths, maps.Clone(state), includePreview)
			}
			change.replay(state)
			rememberSubscriptionState(next, journal.paths, state, includePreview)
		}
		states = next
	}
	return states
}

func rememberSubscriptionState(states map[string]map[string]subscriptionView, paths []string, state map[string]subscriptionView, includePreview bool) {
	key := subscriptionPresenceKey(paths, state)
	previous := states[key]
	for path, view := range state {
		// A batch needs only its starting presence. For slot retirement,
		// merge equal presence states by keeping their common slot removals.
		if includePreview || (previous != nil && previous[path].dropSlot != view.dropSlot) {
			view.dropSlot = nil
		}
		state[path] = subscriptionView{presence: view.presence, dropSlot: view.dropSlot}
	}
	states[key] = state
}
