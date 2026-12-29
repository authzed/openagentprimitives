package vz

import (
	"fmt"
	"github.com/authzed/openagentprimitives/pkg/authz/executionlease"
	"sync"
	"time"
)

type leaseUpdate = LeaseUpdate
type localLease struct {
	mu                 sync.Mutex
	boot               string
	absolute, deadline time.Duration
	sequence           uint64
	armed, dead        bool
	now                func() time.Duration
}

func newLocalLease(boot string, absolute time.Duration, now func() time.Duration) *localLease {
	return &localLease{boot: boot, absolute: absolute, now: now}
}
func (l *localLease) accept(u leaseUpdate) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.now()
	if l.dead || (l.armed && n >= l.deadline) || n >= l.absolute {
		l.dead = true
		return fmt.Errorf("helper authorization ended")
	}
	if u.Boot != l.boot || u.Sequence <= l.sequence || u.Deadline <= n || u.Deadline > l.absolute || u.Deadline > n+executionlease.MaxValidity {
		return fmt.Errorf("invalid same-boot lease handoff")
	}
	l.deadline = u.Deadline
	l.sequence = u.Sequence
	l.armed = true
	return nil
}
func (l *localLease) valid() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.now()
	if l.dead || !l.armed || n >= l.absolute || n >= l.deadline {
		if l.armed {
			l.dead = true
		}
		return false
	}
	return true
}
func (l *localLease) revoke() { l.mu.Lock(); l.dead = true; l.mu.Unlock() }
