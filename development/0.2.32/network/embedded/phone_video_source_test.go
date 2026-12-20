package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type phoneVideoTestRecord struct {
	data   []byte
	config bool
}

func TestPhoneVideoSourceConsentAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	source := newPhoneVideoSource(ctx)
	defer source.finish(phoneVideoStopped)
	frame := []byte("borrowed native frame")
	if source.enqueue(frame, true, false) || source.authorized() {
		t.Fatal("frame accepted before system consent")
	}
	if !source.approve() || source.approve() || !source.enqueue(frame, true, false) {
		t.Fatal("system consent did not start exactly one share")
	}
	clear(frame)
	done := make(chan error, 1)
	seen := make(chan phoneVideoTestRecord, 2)
	go func() {
		done <- source.produce(source.ctx, func(data []byte, config bool) error {
			seen <- phoneVideoTestRecord{data: data, config: config}
			return nil
		})
	}()
	waitForLivePhoneSource(t, source)
	if !source.enqueue([]byte("fresh picture"), false, true) {
		t.Fatal("keyframe was rejected")
	}
	select {
	case sent := <-seen:
		if !sent.config || !bytes.Equal(sent.data, []byte("borrowed native frame")) || source.status() != phoneVideoLive {
			t.Fatal("the encoder borrowed memory after it was invalidated or lost the config flag")
		}
	case <-ctx.Done():
		t.Fatal("approved frame was not delivered")
	}
	source.finish(phoneVideoStopped)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("producer did not stop after revocation: %v", err)
	}
	if source.enqueue(frame, false, false) || source.authorized() || source.status() != phoneVideoStopped {
		t.Fatal("frame accepted after the source was stopped")
	}
}

func waitForLivePhoneSource(t *testing.T, source *phoneVideoSource) {
	t.Helper()
	deadline := time.After(time.Second)
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for source.status() != phoneVideoLive {
		select {
		case <-deadline:
			t.Fatal("source did not start")
		case <-source.ctx.Done():
			t.Fatal("source closed before it started")
		case <-poll.C:
		}
	}
}

func TestPhoneVideoSourceRecoversAfterLiveQueueFills(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	source := newPhoneVideoSource(ctx)
	defer source.finish(phoneVideoStopped)
	if !source.approve() || !source.enqueue([]byte("codec config"), true, false) {
		t.Fatal("authorization failed")
	}
	sending, unblock := make(chan struct{}), make(chan struct{})
	records := make(chan phoneVideoTestRecord, 6)
	done := make(chan error, 1)
	go func() {
		done <- source.produce(source.ctx, func(data []byte, config bool) error {
			if bytes.Equal(data, []byte("initial keyframe")) {
				close(sending)
				select {
				case <-unblock:
				case <-source.ctx.Done():
					return source.ctx.Err()
				}
			}
			select {
			case records <- phoneVideoTestRecord{data, config}:
				return nil
			case <-source.ctx.Done():
				return source.ctx.Err()
			}
		})
	}()
	waitForLivePhoneSource(t, source)
	if encoded, sent, needsSync := source.progress(); encoded != 0 || sent != 0 || !needsSync {
		t.Fatalf("a new transport needs fresh video: %d/%d, sync %t", encoded, sent, needsSync)
	}
	if !source.enqueue([]byte("initial keyframe"), false, true) {
		t.Fatal("keyframe was rejected")
	}
	select {
	case <-sending:
	case <-time.After(time.Second):
		t.Fatal("producer did not consume the keyframe")
	}
	for range phoneVideoQueueSize * 4 {
		if !source.enqueue([]byte("stale dependent frame"), false, false) {
			t.Fatal("a full frame queue revoked the share")
		}
	}
	if !source.authorized() || len(source.frames) != 0 {
		t.Fatal("the backlog should be empty while waiting for a new keyframe")
	}
	if encoded, sent, needsSync := source.progress(); encoded != 1+phoneVideoQueueSize*4 || sent != 0 || !needsSync {
		t.Fatalf("dropped pictures counted as writes or missing keyframe demand: %d/%d, sync %t", encoded, sent, needsSync)
	}
	if !source.enqueue([]byte("fresh keyframe"), false, true) ||
		!source.enqueue([]byte("fresh dependent frame"), false, false) {
		t.Fatal("the new reference sequence was rejected")
	}
	close(unblock)
	for _, want := range []phoneVideoTestRecord{
		{[]byte("codec config"), true}, {[]byte("initial keyframe"), false},
		{[]byte("codec config"), true}, {[]byte("fresh keyframe"), false}, {[]byte("fresh dependent frame"), false},
	} {
		select {
		case got := <-records:
			if got.config != want.config || !bytes.Equal(got.data, want.data) {
				t.Fatalf("got %q, want %q", got.data, want.data)
			}
		case <-ctx.Done():
			t.Fatal("frame sequence did not resume after congestion")
		}
	}
	source.finish(phoneVideoStopped)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("resumed producer did not stop after revocation: %v", err)
	}
	if encoded, sent, needsSync := source.progress(); encoded != 3+phoneVideoQueueSize*4 || sent != 3 || needsSync {
		t.Fatalf("expected three complete picture writes and no further requests: %d/%d, sync %t", encoded, sent, needsSync)
	}
}

func TestPhoneSourceMissedReconnectAndFailedWrite(t *testing.T) {
	source := newPhoneVideoSource(t.Context())
	defer source.finish(phoneVideoStopped)
	if !source.approve() {
		t.Fatal("share approval failed")
	}
	ctx, cancel := context.WithTimeout(source.ctx, 2*time.Second)
	defer cancel()
	failed := errors.New("test picture write failed")
	for i := uint32(0); i < 2; i++ {
		done := make(chan error, 1)
		go func() {
			done <- source.produce(ctx, func([]byte, bool) error { return failed })
		}()
		waitForLivePhoneSource(t, source)
		if encoded, sent, sync := source.progress(); encoded != i || sent != 0 || !sync {
			t.Fatalf("new connection without fresh keyframe demand: %d/%d, sync %t", encoded, sent, sync)
		}
		if !source.enqueue([]byte("picture"), false, true) || <-done != failed {
			t.Fatal("expected transport write failure")
		}
		if _, sent, sync := source.progress(); sent != 0 || sync {
			t.Fatal("failed transport write was counted or a keyframe was still missing")
		}
		// No monitor poll in the connecting state.
		source.resetTransport()
	}
}

type phoneVideoTestSocket struct {
	conn net.Conn
}

func (s phoneVideoTestSocket) DialContext(context.Context, string, string) (net.Conn, error) {
	return s.conn, nil
}

func (s phoneVideoTestSocket) ListenTCP(string) (net.Listener, error) {
	return nil, errors.New("unused test listener")
}

func (s phoneVideoTestSocket) IdentityForIP(netip.Addr) (string, string, bool) {
	return "selected-viewer", "", true
}

func TestPhoneVideoSourceWaitsForFreshKeyframeAfterHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	phone, viewer := net.Pipe()
	defer viewer.Close()
	source := newPhoneVideoSource(ctx)
	defer source.finish(phoneVideoStopped)
	if !source.approve() {
		t.Fatal("authorization failed")
	}
	done := make(chan error, 1)
	go func() {
		done <- publishPhoneVideo(source.ctx, phoneVideoTestSocket{phone},
			binding{ip: netip.MustParseAddr("192.0.2.7"), key: "selected-viewer"}, phoneVideoInvitation{}, source.authorized, source.produce)
	}()
	if err := viewer.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if !readPhoneVideoMarker(viewer, phoneVideoH264) {
		t.Fatal("missing handshake marker")
	}
	if !source.enqueue([]byte("sps"), true, false) || !source.enqueue([]byte("pps"), true, false) {
		t.Fatal("codec configuration was rejected during the handshake")
	}
	for i := range 4 * phoneVideoQueueSize {
		if !source.enqueue([]byte("stale picture"), false, i == 0) {
			t.Fatalf("the pending frame at index %d stopped the share", i)
		}
	}
	if _, err := io.WriteString(viewer, phoneVideoRequest); err != nil {
		t.Fatal(err)
	}
	waitForLivePhoneSource(t, source)
	if !source.enqueue([]byte("dependent picture"), false, false) ||
		!source.enqueue([]byte("new keyframe"), false, true) ||
		!source.enqueue([]byte("new dependent picture"), false, false) {
		t.Fatal("fresh pictures were rejected")
	}
	for _, want := range []phoneVideoTestRecord{
		{data: []byte("spspps"), config: true},
		{data: []byte("new keyframe")},
		{data: []byte("new dependent picture")},
	} {
		var header [4]byte
		if _, err := io.ReadFull(viewer, header[:]); err != nil {
			t.Fatal(err)
		}
		flags := binary.BigEndian.Uint32(header[:])
		if int(flags&^phoneVideoConfigFlag) != len(want.data) || (flags&phoneVideoConfigFlag != 0) != want.config {
			t.Fatalf("unexpected record header: %x", header)
		}
		data := make([]byte, len(want.data))
		if _, err := io.ReadFull(viewer, data); err != nil || !bytes.Equal(data, want.data) {
			t.Fatalf("got %q, want %q: %v", data, want.data, err)
		}
	}
	viewer.Close()
	if err := <-done; err != nil {
		t.Fatalf("closing the viewer failed: %v", err)
	}
}

func TestPhoneVideoSourceViewerClosesWhileIdle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	phone, viewer := net.Pipe()
	defer viewer.Close()
	defer phone.Close()
	source := newPhoneVideoSource(ctx)
	defer source.finish(phoneVideoStopped)
	if !source.approve() {
		t.Fatal("authorization failed")
	}
	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- publishPhoneVideo(source.ctx, phoneVideoTestSocket{phone},
			binding{ip: netip.MustParseAddr("192.0.2.7"), key: "selected-viewer"}, phoneVideoInvitation{}, source.authorized,
			func(ctx context.Context, send func([]byte, bool) error) error {
				close(started)
				return source.produce(ctx, send)
			})
	}()
	_ = viewer.SetDeadline(time.Now().Add(time.Second))
	if !readPhoneVideoMarker(viewer, phoneVideoH264) {
		t.Fatal("sender did not start the expected handshake")
	}
	if _, err := io.WriteString(viewer, phoneVideoRequest); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("sender did not begin waiting for frames")
	}
	viewer.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("window closure should end the idle sender normally: %v", err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("idle sender did not notice the viewer's closed socket")
	}
}

func TestPhoneVideoBrokenResumeHandshakeLeavesInvitationUsable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	invitation := phoneVideoInvitation{1, 3, 5}
	for _, drop := range []bool{true, false} {
		phone, viewer := net.Pipe()
		var picture bytes.Buffer
		accepted := make(chan bool, 1)
		done := make(chan error, 1)
		go func() {
			ok, err := acceptPhoneVideo(ctx, viewer, invitation, func() bool { return ctx.Err() == nil }, &picture,
				func(resumable bool) { accepted <- resumable }, true, nil, func(next time.Time) time.Time { return next }, func() {})
			if ok != !drop && err == nil {
				err = errors.New("wrong acceptance result for replacement connection")
			}
			done <- err
		}()
		_ = phone.SetDeadline(time.Now().Add(time.Second))
		_, err := phone.Write(append([]byte(phoneVideoResumableH264), invitation[:]...))
		if err != nil {
			phone.Close()
			t.Fatal(err)
		}
		if !drop {
			if !readPhoneVideoMarker(phone, phoneVideoRequest) {
				phone.Close()
				t.Fatal("replacement with the same invitation was not acknowledged")
			}
			if _, err := phone.Write([]byte{0, 0, 0, 1, 42, 0, 0, 0, 0}); err != nil {
				phone.Close()
				t.Fatal(err)
			}
		}
		phone.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if drop && (len(accepted) != 0 || picture.Len() != 0) {
			t.Fatal("broken replacement reached the viewer")
		}
		if !drop && (len(accepted) != 1 || !<-accepted || !bytes.Equal(picture.Bytes(), []byte{0, 0, 0, 1, 42})) {
			t.Fatal("authorized replacement could not send a full frame")
		}
	}
}

func TestPhoneVideoRecoveryNeedsCompleteMedia(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		phone := binding{ip: netip.MustParseAddr("192.0.2.7"), key: "selected-phone"}
		viewer := netip.MustParseAddr("192.0.2.8")
		network := &phoneRecoveryTestListener{connections: make(chan net.Conn), closed: make(chan struct{}), phone: phone}
		invitation := phoneVideoInvitation{2, 4, 6}
		finished := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			finished <- receivePhoneVideo(ctx, network, viewer, phone, invitation, func() bool { return true }, io.Discard, func() {}, nil)
		}()
		connect := func() net.Conn {
			t.Helper()
			sender, receiver := net.Pipe()
			_ = sender.SetDeadline(time.Now().Add(time.Second))
			select {
			case network.connections <- phoneRecoveryTestConn{Conn: receiver, remote: net.TCPAddrFromAddrPort(netip.AddrPortFrom(phone.ip, 40200))}:
			case <-time.After(time.Second):
				sender.Close()
				receiver.Close()
				t.Fatal("the phone receiver did not accept the test connection")
			}
			if _, err := sender.Write(append([]byte(phoneVideoResumableH264), invitation[:]...)); err != nil || !readPhoneVideoMarker(sender, phoneVideoRequest) {
				sender.Close()
				t.Fatal("the paired phone handshake failed", err)
			}
			return sender
		}
		original := connect()
		if _, err := original.Write([]byte{0, 0, 0, 1, 42}); err != nil {
			t.Fatal(err)
		}
		original.Close()
		synctest.Wait()
		beganRecovery := time.Now()
		time.Sleep(4 * time.Second)
		replacement := connect()
		defer replacement.Close()
		// A successful handshake and an incomplete picture do not end recovery.
		if _, err := replacement.Write([]byte{0, 0, 0, 4, 42}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-finished:
			if !errors.Is(err, errPhoneVideoInterrupted) || time.Since(beganRecovery) != phoneVideoRecoveryWindow {
				t.Fatalf("receiver ended after %v: %v", time.Since(beganRecovery), err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("replacement handshake extended recovery without any complete media")
		}
	})
}

type phoneRecoveryTestConn struct {
	net.Conn
	remote net.Addr
}

func (c phoneRecoveryTestConn) RemoteAddr() net.Addr { return c.remote }

type phoneRecoveryTestListener struct {
	connections chan net.Conn
	closed      chan struct{}
	closeOnce   sync.Once
	phone       binding
}

func (n *phoneRecoveryTestListener) DialContext(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("receiver must not dial")
}

func (n *phoneRecoveryTestListener) ListenTCP(string) (net.Listener, error) { return n, nil }

func (n *phoneRecoveryTestListener) IdentityForIP(ip netip.Addr) (string, string, bool) {
	return n.phone.key, "", ip == n.phone.ip
}

func (n *phoneRecoveryTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-n.connections:
		return conn, nil
	case <-n.closed:
		return nil, net.ErrClosed
	}
}

func (n *phoneRecoveryTestListener) Addr() net.Addr { return &net.TCPAddr{} }

func (n *phoneRecoveryTestListener) Close() error {
	n.closeOnce.Do(func() { close(n.closed) })
	return nil
}

func TestPhoneTouchRelayDropsGestureFromClosedTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		relay := &phoneTouchRelay{}
		oldEpoch, first := relay.begin(t.Context(), func([]byte) error { return nil })
		first()
		forwarded := make(chan []byte, 1)
		newEpoch, second := relay.begin(t.Context(), func(data []byte) error {
			forwarded <- bytes.Clone(data)
			return nil
		})
		defer second()
		old := phoneGesture{100, 150, 200, 250, 60}
		relay.offer(oldEpoch, old)
		relay.offer(newEpoch, old)
		synctest.Wait()
		select {
		case <-forwarded:
			t.Fatal("the receiver forwarded input before the first complete replacement frame")
		default:
		}
		if newEpoch <= oldEpoch {
			t.Fatal("replacement did not get a new playback epoch")
		}
		fresh := phoneGesture{10, 50, 250, 400, 70}
		relay.markReady(newEpoch)
		relay.offer(oldEpoch, old)
		relay.offer(newEpoch, fresh)
		synctest.Wait()
		select {
		case payload := <-forwarded:
			if payload[0] != phoneVideoTouchGesture || binary.BigEndian.Uint16(payload[1:]) != fresh[0] {
				t.Fatalf("wrong gesture after a complete reconnect: %x", payload)
			}
		default:
			t.Fatal("fresh gesture was not forwarded on the replacement connection")
		}
	})
}
