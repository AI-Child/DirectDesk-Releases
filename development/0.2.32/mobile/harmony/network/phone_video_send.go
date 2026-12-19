package main

import (
	"context"
	"encoding/hex"
	"sync"
	"sync/atomic"
	"time"
)

type phoneVideoSender struct {
	id         uint64
	peerID     string
	owner      *phoneAccount
	viewer     binding
	media      *phoneVideoSource
	invitation phoneVideoInvitation
	touch      atomic.Bool
	gestureMu  sync.Mutex
	gesture    phoneGesture
	gestureAt  time.Time
	gestureCtx context.Context
}

var phoneVideoSenders struct {
	sync.Mutex
	next    uint64
	current *phoneVideoSender
}

// Reserve an account-bound share before opening the system permission prompt.
// No connection or capture data is accepted until the native started callback.
func screenVideoInvitation(peerID string) string {
	if peerID == "" || len(peerID) > 256 || !phone.TryLock() {
		return ""
	}
	a := phone.current
	phone.Unlock()
	if a == nil || a.grant.current() == nil {
		return ""
	}
	a.rosterMu.RLock()
	peers, captured := a.pathRoster, a.pathRosterAt
	a.rosterMu.RUnlock()
	if time.Since(captured) > 60*time.Second {
		return ""
	}
	viewer, err := a.targetFromRoster(peerID, peers)
	if err != nil {
		return ""
	}
	invitation, err := pollPhoneVideoInvitation(a.ctx, a.engine, viewer)
	if err != nil || a.grant.current() == nil {
		return ""
	}
	return hex.EncodeToString(invitation[:])
}

func preparePhoneVideo(peerID, requestedInvitation string) uint64 {
	if peerID == "" || len(peerID) > 256 || !phone.TryLock() {
		return 0
	}
	a := phone.current
	phone.Unlock()
	if a == nil || a.grant.current() == nil {
		return 0
	}
	verify, cancel := context.WithTimeout(a.ctx, 6*time.Second)
	viewer, err := a.target(verify, peerID)
	cancel()
	if err != nil || a.grant.current() == nil {
		return 0
	}
	var invitation phoneVideoInvitation
	if requestedInvitation != "" {
		if len(requestedInvitation) != hex.EncodedLen(len(invitation)) {
			return 0
		}
		if _, err := hex.Decode(invitation[:], []byte(requestedInvitation)); err != nil || !invitation.present() {
			return 0
		}
		current, err := pollPhoneVideoInvitation(a.ctx, a.engine, viewer)
		if err != nil || current != invitation || a.grant.current() == nil {
			return 0
		}
	}
	phoneVideoSenders.Lock()
	defer phoneVideoSenders.Unlock()
	if previous := phoneVideoSenders.current; previous != nil && previous.media.status() < phoneVideoStopped {
		return 0
	}
	phoneVideoSenders.next++
	if phoneVideoSenders.next == 0 {
		phoneVideoSenders.next++
	}
	s := &phoneVideoSender{id: phoneVideoSenders.next, peerID: peerID, owner: a, viewer: viewer,
		media: newPhoneVideoSource(a.ctx), invitation: invitation}
	phoneVideoSenders.current = s
	return s.id
}

func lookupPhoneVideo(id uint64) *phoneVideoSender {
	phoneVideoSenders.Lock()
	defer phoneVideoSenders.Unlock()
	s := phoneVideoSenders.current
	if s != nil && s.id == id {
		return s
	}
	return nil
}

func (s *phoneVideoSender) approve() bool {
	if !s.media.approve() {
		return false
	}
	go s.publish()
	return true
}

func (s *phoneVideoSender) enableTouch() bool {
	if !s.invitation.present() || s.media.status() != phoneVideoWaiting {
		return false
	}
	s.touch.Store(true)
	return true
}

func (s *phoneVideoSender) offerTouch(transport context.Context, gesture phoneGesture) {
	s.gestureMu.Lock()
	defer s.gestureMu.Unlock()
	if transport.Err() == nil && s.media.status() == phoneVideoLive && s.owner.grant.current() != nil {
		s.gesture, s.gestureAt = gesture, time.Now()
		s.gestureCtx = transport
	}
}

func (s *phoneVideoSender) pollTouch() (phoneGesture, bool) {
	s.gestureMu.Lock()
	defer s.gestureMu.Unlock()
	transport := s.gestureCtx
	s.gestureCtx = nil
	return s.gesture, transport != nil && time.Since(s.gestureAt) <= 150*time.Millisecond && s.touch.Load() &&
		s.media.status() == phoneVideoLive && s.owner.grant.current() != nil && transport.Err() == nil
}

func (s *phoneVideoSender) publish() {
	end := phoneVideoFailed
	defer func() { s.media.finish(end) }()
	ctx, a := s.media.ctx, s.owner
	go s.watchViewer()
	consented := func() bool {
		return s.media.authorized() && a.grant.current() != nil
	}
	var err error
	if s.invitation.present() {
		var acceptTouch func(context.Context, phoneGesture)
		if s.touch.Load() {
			acceptTouch = s.offerTouch
		}
		err = publishResumablePhoneVideo(ctx, a.engine, s.viewer, s.invitation, consented, s.media, acceptTouch)
	} else {
		err = publishPhoneVideo(ctx, a.engine, s.viewer, s.invitation, consented, s.media.produce)
	}
	if err == nil || ctx.Err() != nil {
		end = phoneVideoStopped
	}
}

func (s *phoneVideoSender) watchViewer() {
	timer := time.NewTicker(12 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-s.media.ctx.Done():
			return
		case <-timer.C:
			verify, cancel := context.WithTimeout(s.media.ctx, 6*time.Second)
			current, err := s.owner.activeTarget(verify, s.peerID)
			cancel()
			if err != nil || current != s.viewer {
				if s.media.ctx.Err() == nil {
					s.media.finish(phoneVideoFailed)
				}
				return
			}
		}
	}
}
