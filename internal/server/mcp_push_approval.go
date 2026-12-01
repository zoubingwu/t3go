package server

import (
	"slices"
	"strings"

	"github.com/google/uuid"
)

// Approval records belong to the thread credential that issued the question.
type pushHookApproval struct {
	id, state, message string
	hooks              object
	answered, approved bool
}

func (m *mcpThreadRegistry) askHook(thread, state, message string, hooks object) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.threads[thread]
	if c == nil {
		return state
	}
	a := pushHookApproval{id: uuid.NewString(), state: state, message: message, hooks: hooks}
	c.hookRequests = append(c.hookRequests, a)
	if n := len(c.hookRequests); n > 8 {
		c.hookRequests = slices.Clone(c.hookRequests[n-8:])
	}
	return state + " request=" + a.id
}

func (m *mcpThreadRegistry) findHook(thread, message string) (pushHookApproval, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.threads[thread]; c != nil {
		for _, a := range c.hookRequests {
			if a.message == message {
				return a, true
			}
		}
	}
	return pushHookApproval{}, false
}

func (m *mcpThreadRegistry) decideHook(thread, message string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.threads[thread]; c != nil {
		for i, a := range c.hookRequests {
			if a.message == message && !a.answered {
				c.hookRequests[i].answered = true
				c.hookRequests[i].approved = ok
			}
		}
	}
}

func (m *mcpThreadRegistry) takeHook(thread, encoded string) (pushHookApproval, bool) {
	state, id, ok := strings.Cut(encoded, " request=")
	if !ok {
		return pushHookApproval{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.threads[thread]; c != nil {
		for i, a := range c.hookRequests {
			if a.id != id {
				continue
			}
			c.hookRequests = slices.Delete(c.hookRequests, i, i+1)
			return a, a.approved && a.state == state
		}
	}
	return pushHookApproval{}, false
}
