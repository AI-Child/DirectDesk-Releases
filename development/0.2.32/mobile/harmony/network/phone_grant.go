package main

import (
	"context"
	"sync"
	"time"
)

type phoneGrant struct {
	token   string
	expires time.Time
}

// The data plane can outlive one access token only while a verified grant
// for the same registered device is current.
type phoneGrantLease struct {
	mu     sync.Mutex
	grant  *phoneGrant
	ctx    context.Context
	cancel context.CancelFunc
	timer  *time.Timer
}

func newPhoneGrantLease() *phoneGrantLease {
	ctx, cancel := context.WithCancel(context.Background())
	return &phoneGrantLease{ctx: ctx, cancel: cancel}
}

func (l *phoneGrantLease) current() *phoneGrant {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil || l.grant == nil || !time.Now().Before(l.grant.expires) {
		return nil
	}
	return l.grant
}

func (l *phoneGrantLease) set(grant *phoneGrant) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.ctx.Err() != nil || !now.Before(grant.expires) || (l.grant != nil && !now.Before(l.grant.expires)) {
		return false
	}
	if l.timer != nil {
		l.timer.Stop()
	}
	l.grant = grant
	l.timer = time.AfterFunc(time.Until(grant.expires), func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.grant == grant {
			l.grant = nil
			l.cancel()
		}
	})
	return true
}

func (l *phoneGrantLease) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.timer != nil {
		l.timer.Stop()
	}
	l.grant = nil
	l.cancel()
}
