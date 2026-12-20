package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	phoneViewApprovalWait   = 90 * time.Second
	phoneViewFirstFrameWait = 8 * time.Second
)

var errPhoneViewApproval = errors.New("等待手机共享超时。")
var errPhoneViewNoVideo = errors.New("手机已同意共享，但电脑还没收到视频画面。")
var errPhoneViewFirstFrame = errors.New("电脑已收到手机视频，但没能解码出第一帧。")
var errPhoneViewDisplay = errors.New("本机无法显示手机画面。请关闭远控窗口后重试。")

type phoneViewSession struct {
	id, requestID string
	peer          binding
	cancel        context.CancelFunc
	finished      chan struct{}
	sharing       atomic.Bool
}

type phoneViewTrace struct {
	firstPacket func()
	firstFrame  func(int, int)
	idleChanged func(bool)
	idle        bool
	touch       func(uint32, phoneGesture)
	hasPicture  bool
	pending     string
	discarding  bool
}

func (t *phoneViewTrace) Write(data []byte) (int, error) {
	for chunk, rest, newline := strings.Cut(string(data), "\n"); t.firstPacket != nil || t.firstFrame != nil || t.touch != nil || t.idleChanged != nil; chunk, rest, newline = strings.Cut(rest, "\n") {
		if !t.discarding && len(t.pending)+len(chunk) <= 128 {
			t.pending += chunk
		} else {
			t.discarding = true
		}
		if !newline {
			break
		}
		if !t.discarding {
			fields := strings.Fields(t.pending)
			if t.firstPacket != nil && len(fields) == 1 && fields[0] == "first-packet" {
				t.firstPacket()
				t.firstPacket = nil
			}
			if t.firstFrame != nil && len(fields) == 3 && fields[0] == "first-frame" {
				width, wErr := strconv.Atoi(fields[1])
				height, hErr := strconv.Atoi(fields[2])
				if wErr == nil && hErr == nil && width >= 2 && width <= 3840 && height >= 2 && height <= 3840 {
					t.firstFrame(width, height)
					t.firstFrame = nil
					t.hasPicture = true
				}
			}
			// The player knows when it actually presented a picture. Heartbeats
			// and transport reconnects alone are not evidence of fresh video.
			if t.hasPicture && t.idleChanged != nil && len(fields) == 1 &&
				(fields[0] == "frame-idle" || fields[0] == "frame-resumed") {
				idle := fields[0] == "frame-idle"
				if idle != t.idle {
					t.idle = idle
					t.idleChanged(idle)
				}
			}
			if t.hasPicture && t.touch != nil && len(fields) == 7 && fields[0] == "phone-gesture" {
				epoch, epochErr := strconv.ParseUint(fields[1], 10, 29)
				var gesture phoneGesture
				valid := epochErr == nil && epoch != 0
				for i := range gesture {
					n, err := strconv.ParseUint(fields[i+2], 10, 16)
					if err != nil {
						valid = false
						break
					}
					gesture[i] = uint16(n)
				}
				if valid && gesture.valid() {
					t.touch(uint32(epoch), gesture)
				}
			}
		}
		t.pending, t.discarding = "", false
	}
	return len(data), nil
}

func (l *link) activePhoneView() *phoneViewSession {
	if l.phoneView != nil {
		select {
		case <-l.phoneView.finished:
			l.phoneView = nil
		default:
		}
	}
	return l.phoneView
}

func (l *link) closePhoneView(id string) {
	if session := l.activePhoneView(); session != nil && (id == "" || id == session.id) {
		session.cancel()
	}
}

func (l *link) phoneViewBindingCurrent(id string, target binding) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return time.Now().Before(l.validUntil) && l.bindings[id] == target
}

func (l *link) openPhoneView(id string) error {
	if id == "" || l.client == nil {
		return errors.New("请登录后选择一台手机在线设备。")
	}
	if l.activePhoneView() != nil {
		return errors.New("请先关闭当前的手机画面窗口。")
	}
	helper, err := os.Executable()
	if err != nil {
		return errors.New("无法定位本机手机画面组件。")
	}
	player := filepath.Join(filepath.Dir(filepath.Dir(helper)), "engines", "moonlight", "DirectDeskPhoneViewer.exe")
	if info, err := os.Stat(player); err != nil || !info.Mode().IsRegular() {
		return errors.New("当前安装包没有手机画面组件。")
	}
	if err := l.refresh(false); err != nil {
		return err
	}
	target := l.bindings[id]
	if !target.alias.IsValid() || !phoneVideoPeerMatches(l.client, target) || !l.phoneViewBindingCurrent(id, target) {
		return errors.New("手机已离线或无法确认设备归属。")
	}
	ctx, cancel := context.WithCancel(l.ctx)
	var invitation phoneVideoInvitation
	rand.Read(invitation[:])
	session := &phoneViewSession{id: id, requestID: hex.EncodeToString(invitation[:]), peer: target, cancel: cancel, finished: make(chan struct{})}
	l.phoneView = session
	network, self := l.client, l.self
	l.emit(response{Kind: "phoneViewWaiting", ID: id, PhoneViewID: session.requestID})
	go func() {
		defer close(session.finished)
		defer cancel()
		err := playPhoneView(ctx, player, network, self, target, invitation, io.Discard,
			func() bool { return l.phoneViewBindingCurrent(id, target) }, func() {
				session.sharing.Store(true)
				l.emit(response{Kind: "phoneViewConnected", ID: id, PhoneViewID: session.requestID})
			}, func() {
				l.emit(response{Kind: "phoneViewReceiving", ID: id, PhoneViewID: session.requestID})
			}, func(width, height int) {
				l.emit(response{Kind: "phoneViewFirstFrame", ID: id, PhoneViewID: session.requestID,
					FrameWidth: width, FrameHeight: height})
			}, func(idle bool) {
				kind := "phoneViewResumed"
				if idle {
					kind = "phoneViewIdle"
				}
				l.emit(response{Kind: kind, ID: id, PhoneViewID: session.requestID})
			})
		kind, message := "phoneViewClosed", ""
		if err != nil && ctx.Err() == nil {
			kind = "phoneViewFailed"
			message = "手机画面连接中断。"
			switch err {
			case errPhoneViewApproval, errPhoneViewNoVideo, errPhoneViewFirstFrame, errPhoneViewDisplay:
				message = err.Error()
			}
		}
		l.emit(response{Kind: kind, ID: id, PhoneViewID: session.requestID, Message: message})
	}()
	return nil
}

func playPhoneView(parent context.Context, player string, network phoneVideoNetwork,
	self netip.Addr, target binding, invitation phoneVideoInvitation, trace io.Writer, viewing func() bool,
	connected, firstPacket func(), firstFrame func(int, int), idleChanged func(bool)) error {
	ctx, stop := context.WithCancelCause(parent)
	defer stop(nil)
	process := exec.CommandContext(ctx, player)
	process.Dir = filepath.Dir(player)
	firstFrameReady := make(chan struct{})
	var hasVideo atomic.Bool
	gestures := &phoneTouchRelay{}
	rendered := &phoneViewTrace{firstPacket: func() {
		hasVideo.Store(true)
		if firstPacket != nil && ctx.Err() == nil {
			firstPacket()
		}
	}, firstFrame: func(width, height int) {
		close(firstFrameReady)
		if firstFrame != nil && ctx.Err() == nil {
			firstFrame(width, height)
		}
	}, idleChanged: func(idle bool) {
		if idleChanged != nil && ctx.Err() == nil {
			idleChanged(idle)
		}
	}, touch: gestures.offer}
	playerOutput := io.MultiWriter(trace, rendered)
	process.Stdout, process.Stderr = playerOutput, playerOutput
	process.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} // CREATE_NO_WINDOW, SDL still shows its window.
	input, err := process.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	if err := process.Start(); err != nil {
		return err
	}
	finished := make(chan error, 1)
	go func() {
		finished <- process.Wait()
		// Closing the viewer also closes the account listener and socket.
		stop(nil)
	}()
	waiting := time.AfterFunc(phoneViewApprovalWait, func() { stop(errPhoneViewApproval) })
	defer waiting.Stop()
	var firstFrameTimer *time.Timer
	err = receivePhoneVideo(ctx, network, self, target, invitation, viewing, input, func() {
		waiting.Stop()
		firstFrameTimer = time.AfterFunc(phoneViewFirstFrameWait, func() {
			select {
			case <-firstFrameReady:
			default:
				if hasVideo.Load() {
					stop(errPhoneViewFirstFrame)
				} else {
					stop(errPhoneViewNoVideo)
				}
			}
		})
		connected()
	}, gestures)
	if firstFrameTimer != nil {
		defer firstFrameTimer.Stop()
	}
	input.Close()
	if err != nil {
		stop(err)
	}
	playerErr := <-finished
	cause := context.Cause(ctx)
	if cause == errPhoneViewApproval || cause == errPhoneViewNoVideo || cause == errPhoneViewFirstFrame {
		return cause
	}
	var exit *exec.ExitError
	if parent.Err() == nil && errors.As(playerErr, &exit) {
		switch exit.ExitCode() {
		case 2, 3, 6: // Player or window initialization, redraw, or presentation failed.
			return errPhoneViewDisplay
		case 5, 7: // Malformed video or stream ended before rendering a frame.
			select {
			case <-firstFrameReady:
			default:
				if hasVideo.Load() {
					return errPhoneViewFirstFrame
				}
				return errPhoneViewNoVideo
			}
		}
	}
	if err != nil && playerErr == nil {
		// A normal window close cancels a pending listener read.
		return nil
	}
	if err != nil {
		return err
	}
	return playerErr
}
