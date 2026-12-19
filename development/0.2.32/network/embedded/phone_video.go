package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

const phoneVideoPort uint16 = 48025
const phoneVideoRequest = "DDVIEW\x00\x02"
const phoneVideoH264 = "DDH264\x00\x02"
const phoneVideoInvitedH264 = "DDH264\x00\x03"
const phoneVideoResumableH264 = "DDH264\x00\x04"
const phoneVideoTouchH264 = "DDH264\x00\x05"
const phoneVideoCheckInvitation = "DDASKV\x00\x01"
const phoneVideoTimeout = 2 * time.Second
const phoneVideoConfigFlag uint32 = 1 << 31
const phoneVideoMaxConfigBytes = 64 * 1024
const phoneVideoMaxFrameBytes = 8 * 1024 * 1024
const phoneVideoRecoveryWindow = 6 * time.Second
const phoneVideoHeartbeat = 2 * time.Second
const phoneVideoKeepalive uint32 = 1 << 30
const phoneVideoViewerClosed byte = 1
const phoneVideoTouchGesture byte = 2

// Used only on the local player's stdin. This value exceeds the wire frame limit.
const phonePlaybackEpochFlag uint32 = 1 << 29

var errPhoneVideoUnaccepted = errors.New("viewer did not accept phone screen sharing")
var errPhoneVideoInterrupted = errors.New("phone screen share transport interrupted")

type phoneVideoNetwork interface {
	DialContext(context.Context, string, string) (net.Conn, error)
	ListenTCP(string) (net.Listener, error)
	IdentityForIP(netip.Addr) (key string, fqdn string, ok bool)
}

type phoneVideoInvitation [16]byte

// One human-operated tap or straight drag, in normalized display coordinates.
type phoneGesture [5]uint16

func (g phoneGesture) valid() bool {
	return g[0] <= 10000 && g[1] <= 10000 && g[2] <= 10000 && g[3] <= 10000 && g[4] >= 40 && g[4] <= 800
}

func (i phoneVideoInvitation) present() bool { return i != (phoneVideoInvitation{}) }

// Only the phone selected by the receiver can retrieve the active invitation.
// Polling opens no listener on the phone and does not consent to capture.
func pollPhoneVideoInvitation(ctx context.Context, n phoneVideoNetwork, viewer binding) (phoneVideoInvitation, error) {
	var invitation phoneVideoInvitation
	if !phoneVideoPeerMatches(n, viewer) {
		return invitation, errors.New("phone view request peer changed")
	}
	ctx, cancel := context.WithTimeout(ctx, phoneVideoTimeout)
	defer cancel()
	conn, err := n.DialContext(ctx, "tcp", netip.AddrPortFrom(viewer.ip, phoneVideoPort).String())
	if err != nil {
		return invitation, err
	}
	defer conn.Close()
	unwatch := context.AfterFunc(ctx, func() { conn.Close() })
	defer unwatch()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return invitation, err
	}
	if !phoneVideoPeerMatches(n, viewer) || ctx.Err() != nil {
		return invitation, errors.New("phone view request peer changed")
	}
	if _, err := io.WriteString(conn, phoneVideoCheckInvitation); err != nil {
		return invitation, err
	}
	if _, err := io.ReadFull(conn, invitation[:]); err != nil {
		return phoneVideoInvitation{}, err
	}
	if !invitation.present() || ctx.Err() != nil || !phoneVideoPeerMatches(n, viewer) {
		return phoneVideoInvitation{}, errors.New("phone view request ended")
	}
	return invitation, nil
}

func phoneVideoPeerMatches(n phoneVideoNetwork, target binding) bool {
	if !streamOverlayIP(target.ip) || target.key == "" {
		return false
	}
	key, _, ok := n.IdentityForIP(target.ip)
	return ok && key == target.key
}

// The phone dials out to its locally approved viewer. The media path works
// with inbound traffic blocked on the phone. The callback must use the
// system-authorized capture and finish when its context is cancelled. It must
// call send serially, once per complete Annex B access unit or codec config.
func publishPhoneVideo(ctx context.Context, n phoneVideoNetwork, viewer binding, invitation phoneVideoInvitation,
	consented func() bool, produce func(context.Context, func(data []byte, config bool) error) error) error {
	_, err := publishPhoneVideoConnection(ctx, n, viewer, invitation, false, consented, produce, nil)
	return err
}

func publishResumablePhoneVideo(ctx context.Context, n phoneVideoNetwork, viewer binding, invitation phoneVideoInvitation,
	consented func() bool, source *phoneVideoSource, touch func(context.Context, phoneGesture)) error {
	connected, err := publishPhoneVideoConnection(ctx, n, viewer, invitation, true, consented, source.produce, touch)
	if !connected && touch != nil && errors.Is(err, errPhoneVideoUnaccepted) && consented() && ctx.Err() == nil {
		touch = nil
		connected, err = publishPhoneVideoConnection(ctx, n, viewer, invitation, true, consented, source.produce, nil)
	}
	if !connected && errors.Is(err, errPhoneVideoUnaccepted) && consented() && ctx.Err() == nil {
		return publishPhoneVideo(ctx, n, viewer, invitation, consented, source.produce)
	}
	var until time.Time
	var attemptStarted time.Time
	for err != nil && ctx.Err() == nil && consented() && phoneVideoPeerMatches(n, viewer) {
		if until.IsZero() || (connected && time.Since(attemptStarted) >= phoneVideoRecoveryWindow) {
			until = time.Now().Add(phoneVideoRecoveryWindow)
		}
		if !time.Now().Before(until) {
			break
		}
		source.resetTransport()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		attemptStarted = time.Now()
		connected, err = publishPhoneVideoConnection(ctx, n, viewer, invitation, true, consented, source.produce, touch)
	}
	return err
}

func publishPhoneVideoConnection(ctx context.Context, n phoneVideoNetwork, viewer binding, invitation phoneVideoInvitation,
	resume bool, consented func() bool, produce func(context.Context, func(data []byte, config bool) error) error,
	touch func(context.Context, phoneGesture)) (bool, error) {
	valid := func() bool { return ctx.Err() == nil && consented() && phoneVideoPeerMatches(n, viewer) }
	if !valid() {
		return false, errors.New("phone screen share is not authorized")
	}
	dial, cancel := context.WithTimeout(ctx, phoneVideoTimeout)
	conn, err := n.DialContext(dial, "tcp", netip.AddrPortFrom(viewer.ip, phoneVideoPort).String())
	cancel()
	if err != nil {
		return false, err
	}
	defer conn.Close()
	stopWatch := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() { stopWatch() }()
	if err := conn.SetReadDeadline(time.Now().Add(phoneVideoTimeout)); err != nil {
		return false, err
	}
	stream := phoneVideoWriter{conn: conn, valid: valid}
	marker := phoneVideoH264
	if invitation.present() {
		marker = phoneVideoInvitedH264
	}
	if resume {
		marker = phoneVideoResumableH264
	}
	if touch != nil {
		marker = phoneVideoTouchH264
	}
	if err := stream.write([]byte(marker)); err != nil {
		return false, err
	}
	if invitation.present() {
		if err := stream.write(invitation[:]); err != nil {
			return false, err
		}
	}
	if !readPhoneVideoMarker(conn, phoneVideoRequest) || !valid() {
		return false, errPhoneVideoUnaccepted
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return true, err
	}
	streamCtx, end := context.WithCancel(ctx)
	defer end()
	stream.valid = func() bool { return streamCtx.Err() == nil && valid() }
	var stopCapture func()
	if resume {
		if !stopWatch() {
			return true, ctx.Err()
		}
		stopCapture = sync.OnceFunc(stream.closeFromPhone)
		stopWatch = context.AfterFunc(ctx, stopCapture)
		go stream.keepAlive(streamCtx, end)
	}
	var offerTouch func(phoneGesture)
	if touch != nil {
		offerTouch = func(gesture phoneGesture) { touch(streamCtx, gesture) }
	}
	var viewerClosed atomic.Bool
	go func() {
		// An explicit viewer stop ends consent for this session. A socket
		// loss cancels only this connection so the same invitation can resume.
		if readPhoneViewerControls(conn, stream.valid, offerTouch) && resume {
			viewerClosed.Store(true)
		}
		end()
	}()
	err = produce(streamCtx, stream.send)
	if resume {
		if viewerClosed.Load() {
			return true, nil
		}
		if ctx.Err() != nil {
			stopCapture()
			return true, ctx.Err()
		}
		if err == nil {
			return true, stream.control(0)
		}
		return true, err
	}
	if ctx.Err() == nil && streamCtx.Err() != nil {
		return true, nil
	}
	return true, err
}

func readPhoneViewerControls(reader io.Reader, valid func() bool, touch func(phoneGesture)) bool {
	var command [1]byte
	var payload [10]byte
	for valid() {
		if _, err := io.ReadFull(reader, command[:]); err != nil {
			return false
		}
		if command[0] == phoneVideoViewerClosed {
			return true
		}
		if command[0] != phoneVideoTouchGesture || touch == nil {
			return false
		}
		if _, err := io.ReadFull(reader, payload[:]); err != nil || !valid() {
			return false
		}
		var gesture phoneGesture
		for i := range gesture {
			gesture[i] = binary.BigEndian.Uint16(payload[i*2:])
		}
		if !gesture.valid() {
			return false
		}
		touch(gesture)
	}
	return false
}

type phoneTouchRelay struct {
	mu      sync.Mutex
	epoch   uint32
	pending chan phoneGesture
	ready   bool
}

func (r *phoneTouchRelay) offer(epoch uint32, gesture phoneGesture) {
	if !gesture.valid() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ready || epoch != r.epoch || r.pending == nil {
		return
	}
	select {
	case r.pending <- gesture:
	default:
	}
}

func (r *phoneTouchRelay) begin(ctx context.Context, send func([]byte) error) (uint32, func()) {
	r.mu.Lock()
	if r.pending != nil || r.epoch == phonePlaybackEpochFlag-1 {
		r.mu.Unlock()
		return 0, nil
	}
	epoch := r.epoch + 1
	queue := make(chan phoneGesture, 1)
	r.epoch = epoch
	r.pending = queue
	r.ready = false
	r.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case gesture := <-queue:
				var data [11]byte
				data[0] = phoneVideoTouchGesture
				for i, value := range gesture {
					binary.BigEndian.PutUint16(data[1+i*2:], value)
				}
				if ctx.Err() != nil || send(data[:]) != nil {
					return
				}
			}
		}
	}()
	return epoch, func() {
		cancel()
		r.mu.Lock()
		if r.pending == queue {
			r.pending = nil
			r.ready = false
		}
		r.mu.Unlock()
	}
}

func (r *phoneTouchRelay) markReady(epoch uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch == r.epoch && r.pending != nil {
		r.ready = true
	}
}

type phoneVideoWriter struct {
	conn       net.Conn
	valid      func() bool
	mu         sync.Mutex
	incomplete bool
}

func (w *phoneVideoWriter) send(data []byte, config bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var header [4]byte
	if err := phoneVideoHeader(&header, len(data), config); err != nil {
		return err
	}
	w.incomplete = true
	if err := w.write(header[:]); err != nil {
		return err
	}
	if err := w.write(data); err != nil {
		return err
	}
	w.incomplete = false
	return nil
}

func (w *phoneVideoWriter) control(code uint32) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], code)
	return w.write(header[:])
}

func (w *phoneVideoWriter) closeFromPhone() {
	defer w.conn.Close()
	if !w.mu.TryLock() {
		return
	}
	defer w.mu.Unlock()
	if !w.incomplete && w.conn.SetWriteDeadline(time.Now().Add(100*time.Millisecond)) == nil {
		var end [4]byte
		_, _ = w.conn.Write(end[:])
	}
}

func (w *phoneVideoWriter) keepAlive(ctx context.Context, stop context.CancelFunc) {
	timer := time.NewTicker(phoneVideoHeartbeat)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if w.control(phoneVideoKeepalive) != nil {
				stop()
				return
			}
		}
	}
}

func phoneVideoHeader(header *[4]byte, size int, config bool) error {
	limit, flags := phoneVideoMaxFrameBytes, uint32(0)
	if config {
		limit, flags = phoneVideoMaxConfigBytes, phoneVideoConfigFlag
	}
	if size <= 0 || size > limit {
		return errors.New("phone video record size is invalid")
	}
	binary.BigEndian.PutUint32(header[:], uint32(size)|flags)
	return nil
}

func (w *phoneVideoWriter) write(data []byte) error {
	if !w.valid() {
		return errors.New("phone screen share ended")
	}
	if err := w.conn.SetWriteDeadline(time.Now().Add(phoneVideoTimeout)); err != nil {
		return err
	}
	n, err := w.conn.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return err
}

// Only the selected phone may send video to this receiver. It supplies
// Annex B H.264 records whose four-byte big-endian length is flagged for
// codec config in the top bit. The decoder requires a keyframe first.
func receivePhoneVideo(ctx context.Context, n phoneVideoNetwork, self netip.Addr, phone binding, invitation phoneVideoInvitation,
	viewing func() bool, destination io.Writer, connected func(), gestures *phoneTouchRelay) error {
	var recoveryDeadline atomic.Pointer[time.Time]
	valid := func() bool {
		deadline := recoveryDeadline.Load()
		return ctx.Err() == nil && viewing() && phoneVideoPeerMatches(n, phone) &&
			(deadline == nil || time.Now().Before(*deadline))
	}
	limitDeadline := func(next time.Time) time.Time {
		if deadline := recoveryDeadline.Load(); deadline != nil && deadline.Before(next) {
			return *deadline
		}
		return next
	}
	if !streamOverlayIP(self) || self == phone.ip || !valid() {
		return errors.New("phone screen share peer changed")
	}
	listener, err := n.ListenTCP(netip.AddrPortFrom(self, phoneVideoPort).String())
	if err != nil {
		return err
	}
	defer listener.Close()
	stopWatch := context.AfterFunc(ctx, func() { listener.Close() })
	defer stopWatch()
	started, resumable := false, false
	active := func(resume bool) {
		resumable = resume
		if !started {
			started = true
			connected()
		}
	}
	for valid() {
		var waiting *time.Timer
		if deadline := recoveryDeadline.Load(); deadline != nil {
			// Only close the listener while waiting for a TCP connection.
			// An accepted socket is limited by the same deadline below.
			waiting = time.AfterFunc(time.Until(*deadline), func() { listener.Close() })
		}
		conn, err := listener.Accept()
		if waiting != nil {
			waiting.Stop()
		}
		if err != nil {
			if recoveryDeadline.Load() != nil && ctx.Err() == nil {
				return errPhoneVideoInterrupted
			}
			return err
		}
		source, parseErr := netip.ParseAddrPort(conn.RemoteAddr().String())
		if parseErr != nil || source.Addr().Unmap() != phone.ip || !valid() {
			conn.Close()
			continue
		}
		accepted, err := acceptPhoneVideo(ctx, conn, invitation, valid, destination, active, resumable, gestures,
			limitDeadline, func() { recoveryDeadline.Store(nil) })
		if resumable && errors.Is(err, errPhoneVideoInterrupted) && valid() {
			// A replacement handshake alone does not restart the recovery budget.
			if recoveryDeadline.Load() == nil {
				until := time.Now().Add(phoneVideoRecoveryWindow)
				recoveryDeadline.Store(&until)
			}
			continue
		}
		if accepted || err != nil {
			return err
		}
	}
	if recoveryDeadline.Load() != nil && ctx.Err() == nil {
		return errPhoneVideoInterrupted
	}
	return errors.New("phone screen share ended")
}

func acceptPhoneVideo(ctx context.Context, conn net.Conn, invitation phoneVideoInvitation, valid func() bool,
	destination io.Writer, connected func(bool), resumeOnly bool, gestures *phoneTouchRelay,
	limitDeadline func(time.Time) time.Time, frameReceived func()) (bool, error) {
	defer conn.Close()
	stopWatch := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() { stopWatch() }()
	if err := conn.SetDeadline(limitDeadline(time.Now().Add(phoneVideoTimeout))); err != nil {
		return false, err
	}
	var marker [8]byte
	if _, err := io.ReadFull(conn, marker[:]); err != nil || !valid() {
		return false, nil
	}
	touch := string(marker[:]) == phoneVideoTouchH264
	resume := touch || string(marker[:]) == phoneVideoResumableH264
	switch string(marker[:]) {
	case phoneVideoCheckInvitation:
		if invitation.present() && !resumeOnly {
			_, _ = conn.Write(invitation[:])
		}
		return false, nil
	case phoneVideoTouchH264, phoneVideoResumableH264, phoneVideoInvitedH264:
		if resumeOnly && !resume {
			return false, nil
		}
		var received phoneVideoInvitation
		if _, err := io.ReadFull(conn, received[:]); err != nil || !invitation.present() || received != invitation || !valid() {
			return false, nil
		}
	case phoneVideoH264:
		// Legacy mobile builds can still start an explicitly selected share.
		if resumeOnly {
			return false, nil
		}
	default:
		return false, nil
	}
	_, err := io.WriteString(conn, phoneVideoRequest)
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		if resume {
			// We have not acknowledged this transport. Keep the existing invitation and its deadline.
			return false, nil
		}
		return true, err
	}
	if resume {
		if !stopWatch() {
			return true, ctx.Err()
		}
		var commands sync.Mutex
		var closed bool
		send := func(command []byte, terminal bool) error {
			commands.Lock()
			defer commands.Unlock()
			if closed || (!terminal && !valid()) {
				return net.ErrClosed
			}
			closed = terminal
			if err := conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				return err
			}
			_, err := conn.Write(command)
			return err
		}
		stopViewer := sync.OnceFunc(func() {
			_ = send([]byte{phoneVideoViewerClosed}, true)
			conn.Close()
		})
		stopWatch = context.AfterFunc(ctx, stopViewer)
		connected(true)
		var touchEpoch uint32
		if touch && gestures != nil {
			epoch, stopTouch := gestures.begin(ctx, func(command []byte) error { return send(command, false) })
			if stopTouch == nil {
				return true, errors.New("phone touch transport could not be started")
			}
			touchEpoch = epoch
			defer stopTouch()
			var marker [4]byte
			binary.BigEndian.PutUint32(marker[:], phonePlaybackEpochFlag|epoch)
			if written, err := destination.Write(marker[:]); err != nil {
				return true, err
			} else if written != len(marker) {
				return true, io.ErrShortWrite
			}
		}
		err := receiveResumablePhoneVideo(conn, valid, destination, limitDeadline, func() {
			frameReceived()
			if touchEpoch != 0 {
				gestures.markReady(touchEpoch)
				touchEpoch = 0
			}
		})
		if ctx.Err() != nil {
			stopViewer()
		}
		return true, err
	}
	connected(false)
	_, err = io.Copy(destination, phoneVideoReader{conn: conn, stillPaired: valid})
	return true, err
}

func receiveResumablePhoneVideo(conn net.Conn, valid func() bool, destination io.Writer,
	limitDeadline func(time.Time) time.Time, frameWritten func()) error {
	// Never expose a partial compressed record to the player. A replacement
	// TCP connection starts at a new complete keyframe, in the same window.
	var decoderConfig, frame []byte
	var header [4]byte
	for valid() {
		if err := conn.SetReadDeadline(limitDeadline(time.Now().Add(phoneVideoRecoveryWindow))); err != nil {
			return errPhoneVideoInterrupted
		}
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return errPhoneVideoInterrupted
		}
		value := binary.BigEndian.Uint32(header[:])
		if value == 0 {
			return nil
		}
		if value == phoneVideoKeepalive {
			continue
		}
		config, length := value&phoneVideoConfigFlag != 0, int(value&^phoneVideoConfigFlag)
		if length <= 0 || length > phoneVideoMaxFrameBytes || (config && length > phoneVideoMaxConfigBytes-len(decoderConfig)) {
			return errors.New("phone screen share record is invalid")
		}
		if config {
			previous := len(decoderConfig)
			decoderConfig = append(decoderConfig, make([]byte, length)...)
			if _, err := io.ReadFull(conn, decoderConfig[previous:]); err != nil {
				return errPhoneVideoInterrupted
			}
			continue
		}
		if cap(frame) < length {
			frame = make([]byte, length)
		}
		frame = frame[:length]
		if _, err := io.ReadFull(conn, frame); err != nil {
			return errPhoneVideoInterrupted
		}
		if !valid() {
			break
		}
		if len(decoderConfig) != 0 {
			binary.BigEndian.PutUint32(header[:], uint32(len(decoderConfig))|phoneVideoConfigFlag)
			if _, err := destination.Write(header[:]); err != nil {
				return err
			}
			if _, err := destination.Write(decoderConfig); err != nil {
				return err
			}
			decoderConfig = decoderConfig[:0]
		}
		binary.BigEndian.PutUint32(header[:], uint32(length))
		if _, err := destination.Write(header[:]); err != nil {
			return err
		}
		if _, err := destination.Write(frame); err != nil {
			return err
		}
		frameWritten()
	}
	return errors.New("phone screen share peer changed")
}

type phoneVideoReader struct {
	conn        net.Conn
	stillPaired func() bool
}

func (r phoneVideoReader) Read(data []byte) (int, error) {
	if !r.stillPaired() {
		return 0, errors.New("phone screen share peer changed")
	}
	n, err := r.conn.Read(data)
	if n > 0 && !r.stillPaired() {
		return 0, errors.New("phone screen share peer changed")
	}
	return n, err
}

func readPhoneVideoMarker(reader io.Reader, expected string) bool {
	var marker [8]byte
	n, err := io.ReadFull(reader, marker[:])
	return err == nil && string(marker[:n]) == expected
}
