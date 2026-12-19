package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	errDirectoryReadUnavailable = fmt.Errorf("设备目录暂时无法读取：%w", errTemporarilyUnavailable)
	errDirectoryDeferred        = errors.New("设备目录暂时无法读取，正在重试。")
)

// A temporary read failure cannot grant any new authority. Hold only the
// previous directory's unexpired window and stop the captured streams at its end.
type directoryGrace struct {
	mu        sync.Mutex
	deadline  time.Time
	timer     *time.Timer
	finished  bool
	streams   []*streamForwarder
	stopPhone context.CancelFunc
}

func beginDirectoryGrace(deadline time.Time, streams []*streamForwarder, stopPhone context.CancelFunc) *directoryGrace {
	g := &directoryGrace{deadline: deadline, streams: streams, stopPhone: stopPhone}
	for _, f := range streams {
		f.directoryPending.Store(true)
	}
	g.mu.Lock()
	g.timer = time.AfterFunc(time.Until(deadline), func() { g.finish(false) })
	g.mu.Unlock()
	return g
}

func (g *directoryGrace) finish(verified bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.finished {
		return false
	}
	g.finished = true
	g.timer.Stop()
	keep := verified && time.Now().Before(g.deadline)
	for _, f := range g.streams {
		if keep {
			f.directoryPending.Store(false)
		} else {
			f.cancel()
		}
	}
	if !keep && g.stopPhone != nil {
		g.stopPhone()
	}
	return keep
}

func (l *link) keepVerifiedDirectory() bool {
	if l.ctx.Err() != nil {
		return false
	}
	if l.directoryGrace != nil {
		return time.Now().Before(l.directoryGrace.deadline)
	}
	l.mu.RLock()
	deadline := l.validUntil
	l.mu.RUnlock()
	phone := l.activePhoneView()
	if phone != nil && !phone.sharing.Load() {
		phone.cancel()
		phone = nil
	}
	if !time.Now().Before(deadline) || (l.host == nil && len(l.viewers) == 0 && phone == nil) {
		return false
	}
	streams := make([]*streamForwarder, 0, len(l.viewers)+1)
	if l.host != nil {
		streams = append(streams, l.host)
	}
	for _, viewer := range l.viewers {
		streams = append(streams, viewer.forwarder)
	}
	var stopPhone context.CancelFunc
	if phone != nil {
		stopPhone = phone.cancel
	}
	l.directoryGrace = beginDirectoryGrace(deadline, streams, stopPhone)
	return true
}

func (l *link) endDirectoryGrace(verified bool) bool {
	if l.directoryGrace == nil {
		return true
	}
	g := l.directoryGrace
	l.directoryGrace = nil
	return g.finish(verified)
}
