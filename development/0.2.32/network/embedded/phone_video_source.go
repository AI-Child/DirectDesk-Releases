package main

import (
	"bytes"
	"context"
	"sync"
)

const (
	phoneVideoWaiting uint32 = iota + 1
	phoneVideoConnecting
	phoneVideoLive
	phoneVideoStopped
	phoneVideoFailed
)

const phoneVideoQueueSize = 16

type phoneVideoFrame struct {
	data   []byte
	config []byte
}

// The encoder supplies borrowed memory and must never wait on the network.
// Drop a congested backlog as a unit and restart at a keyframe. Sending
// later dependent frames from a discarded group would corrupt playback.
type phoneVideoSource struct {
	ctx           context.Context
	cancel        context.CancelFunc
	frames        chan phoneVideoFrame
	mu            sync.Mutex
	state         uint32
	queued        int
	started       bool
	pictures      uint32
	written       uint32
	codecConfig   []byte
	pendingConfig []byte
}

// Keep codec output and complete transport writes separate. Neither a
// keepalive nor an accepted-but-discarded picture is a delivered video frame.
func (s *phoneVideoSource) progress() (pictures, written uint32, waitingForKeyframe bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pictures, s.written, s.state == phoneVideoLive && s.ctx.Err() == nil && !s.started
}

func newPhoneVideoSource(parent context.Context) *phoneVideoSource {
	ctx, cancel := context.WithCancel(parent)
	return &phoneVideoSource{ctx: ctx, cancel: cancel, frames: make(chan phoneVideoFrame, phoneVideoQueueSize), state: phoneVideoWaiting}
}

func (s *phoneVideoSource) approve() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.state != phoneVideoWaiting {
		return false
	}
	s.state = phoneVideoConnecting
	return true
}

func (s *phoneVideoSource) status() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil && s.state < phoneVideoStopped {
		return phoneVideoStopped
	}
	return s.state
}

func (s *phoneVideoSource) authorized() bool {
	state := s.status()
	return state == phoneVideoConnecting || state == phoneVideoLive
}

func (s *phoneVideoSource) resetTransport() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == phoneVideoLive {
		s.state = phoneVideoConnecting
		// The next transport must write its own first picture.
		s.written = 0
		s.started = false
		s.discardFramesLocked()
	}
}

func (s *phoneVideoSource) enqueue(data []byte, config, keyframe bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.state < phoneVideoConnecting || s.state >= phoneVideoStopped {
		return false
	}
	limit := phoneVideoMaxFrameBytes
	if config {
		limit = phoneVideoMaxConfigBytes
	}
	if len(data) == 0 || len(data) > limit {
		s.finishLocked(phoneVideoFailed)
		return false
	}
	if config {
		if len(data) > phoneVideoMaxConfigBytes-len(s.pendingConfig) {
			s.finishLocked(phoneVideoFailed)
			return false
		}
		s.pendingConfig = append(s.pendingConfig, data...)
		return true
	}
	s.pictures++
	if len(s.pendingConfig) != 0 {
		s.codecConfig, s.pendingConfig = s.pendingConfig, nil
		s.started = false
	}
	if s.state != phoneVideoLive {
		return true
	}
	const maxQueued = phoneVideoMaxFrameBytes + phoneVideoMaxConfigBytes
	if len(s.frames) == cap(s.frames) || len(data)+len(s.codecConfig) > maxQueued-s.queued {
		s.discardFramesLocked()
		s.started = false
	}
	if !s.started && !keyframe {
		return true
	}
	frame := phoneVideoFrame{data: bytes.Clone(data)}
	if !s.started {
		frame.config = s.codecConfig
		s.started = true
	}
	s.queued += len(frame.data) + len(frame.config)
	s.frames <- frame
	return true
}

func (s *phoneVideoSource) produce(ctx context.Context, send func([]byte, bool) error) error {
	s.mu.Lock()
	if s.state == phoneVideoConnecting {
		s.state = phoneVideoLive
	}
	s.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case frame := <-s.frames:
			s.mu.Lock()
			s.queued -= len(frame.data) + len(frame.config)
			s.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(frame.config) != 0 {
				if err := send(frame.config, true); err != nil {
					return err
				}
			}
			if err := send(frame.data, false); err != nil {
				return err
			}
			s.mu.Lock()
			s.written++
			s.mu.Unlock()
		}
	}
}

func (s *phoneVideoSource) finish(state uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finishLocked(state)
}

func (s *phoneVideoSource) finishLocked(state uint32) {
	if s.state < phoneVideoStopped {
		s.state = state
	}
	s.cancel()
	s.codecConfig, s.pendingConfig = nil, nil
	s.discardFramesLocked()
}

func (s *phoneVideoSource) discardFramesLocked() {
	for {
		select {
		case frame := <-s.frames:
			s.queued -= len(frame.data) + len(frame.config)
		default:
			return
		}
	}
}
