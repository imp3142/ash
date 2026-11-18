package casework

import "sync"

// Event is something that changed in a case, for a page watching it.
type Event struct {
	Case int64  `json:"case_id"`
	Type string `json:"type"` // case, node, activity, chat, approval
	Data any    `json:"data"`
}

// Bus fans case events out to whoever is watching. A slow watcher loses
// events rather than stalling the agents; the page reloads the case when it
// reconnects, so nothing is lost for good.
type Bus struct {
	mu   sync.Mutex
	subs map[int64]map[chan Event]bool
}

// NewBus returns an empty bus.
func NewBus() *Bus { return &Bus{subs: map[int64]map[chan Event]bool{}} }

// Subscribe watches one case, or every case with id 0.
func (b *Bus) Subscribe(caseID int64) (<-chan Event, func()) {
	ch := make(chan Event, 256)
	b.mu.Lock()
	if b.subs[caseID] == nil {
		b.subs[caseID] = map[chan Event]bool{}
	}
	b.subs[caseID][ch] = true
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if b.subs[caseID][ch] {
			delete(b.subs[caseID], ch)
			close(ch)
		}
		b.mu.Unlock()
	}
}

// Publish sends an event to the case's watchers and to those watching all.
func (b *Bus) Publish(e Event) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range []int64{e.Case, 0} {
		for ch := range b.subs[id] {
			select {
			case ch <- e:
			default:
			}
		}
		if e.Case == 0 {
			break
		}
	}
}
