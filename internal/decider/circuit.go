package decider

import (
	"sync"
	"time"
)

const defaultCircuitCooldown = 5 * time.Minute

// CircuitBreaker temporarily suppresses calls to a failing upstream capability
// (such as Google Search grounding) for a configurable cooldown duration.
type CircuitBreaker struct {
	mu        sync.Mutex
	cooldown  time.Duration
	openUntil time.Time
	now       func() time.Time
}

func NewCircuitBreaker(cooldown time.Duration) *CircuitBreaker {
	if cooldown <= 0 {
		cooldown = defaultCircuitCooldown
	}
	return &CircuitBreaker{
		cooldown: cooldown,
		now:      time.Now,
	}
}

// Allow reports whether the circuit is closed (or its cooldown has expired).
func (cb *CircuitBreaker) Allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return !cb.now().Before(cb.openUntil)
}

// RecordSuccess closes the circuit immediately.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	cb.openUntil = time.Time{}
	cb.mu.Unlock()
}

// RecordFailure opens the circuit for the configured cooldown period.
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	cb.openUntil = cb.now().Add(cb.cooldown)
	cb.mu.Unlock()
}
