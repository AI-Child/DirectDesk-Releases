package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

var errRouteUnavailable = errors.New("这条线路暂时无法连接目标设备。")

type desktopRecoveryNetwork interface {
	desktopPathNetwork
	desktopProbeNetwork
	DesktopPathMatches(netip.Addr, string, bool) bool
}

const (
	// Streaming video can still arrive after the input path has died. Check
	// both directions before the media host expires a silent controller.
	recoveryKeepalive    = 600 * time.Millisecond
	recoveryHeartbeatMin = 300 * time.Millisecond
	recoveryHeartbeatMax = 950 * time.Millisecond
	recoveryIdle         = 30 * time.Second
	recoveryReply        = 1800 * time.Millisecond

	// Keep two independent observations while avoiding two consecutive TCP
	// timeouts when the current route is completely silent.
	recoveryProbeSpacing = 200 * time.Millisecond
)

// Both one-use challenges are bound to the same already negotiated standby
// path. A lost datagram need not force a new negotiation over the dead path.
type recoveryTokens [2][32]byte
type recoveryPing func(context.Context, bool) bool

var errFreshRecoveryUnsupported = errors.New("peer does not support fresh desktop path recovery")

func registerRecovery(n desktopProbeNetwork, b binding, fromDirect bool, tokens recoveryTokens, initiator bool, valid func() bool) ([]recoveryPing, func()) {
	var pings []recoveryPing
	var releases []func()
	releaseAll := func() {
		for _, release := range releases {
			release()
		}
	}
	for _, pair := range tokens {
		tx, rx := [16]byte(pair[:16]), [16]byte(pair[16:])
		if !initiator {
			tx, rx = rx, tx
		}
		ping, release := n.PrepareDesktopStandbyProbe(b.ip, b.key, !fromDirect, tx, rx, valid)
		if ping == nil || release == nil {
			releaseAll()
			return nil, nil
		}
		pings = append(pings, ping)
		releases = append(releases, release)
	}
	return pings, releaseAll
}

func (f *streamForwarder) holdPathReservation(ip netip.Addr, reservation *desktopPathReservation) (func(), bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ctx.Err() != nil || f.pathReservations[ip] != nil || len(f.pathReservations) >= 16 {
		return nil, false
	}
	if f.pathReservations == nil {
		f.pathReservations = make(map[netip.Addr]*desktopPathReservation)
	}
	f.pathReservations[ip] = reservation
	return func() {
		f.mu.Lock()
		if f.pathReservations[ip] == reservation {
			delete(f.pathReservations, ip)
		}
		f.mu.Unlock()
	}, true
}

func recoveryAuthorization(n desktopRecoveryNetwork, b binding, authorized func() bool) func() bool {
	return func() bool {
		if !authorized() {
			return false
		}
		key, _, ok := n.IdentityForIP(b.ip)
		return ok && key == b.key
	}
}

// An out-of-band proof alone never redirects this host. The paired desktop
// must also request the trial over its existing encrypted control connection.
func (f *streamForwarder) answerPathReservation(c net.Conn, paths desktopPathNetwork, b binding, fromDirect bool, authorized func() bool, releaseSlot func()) {
	n, ok := paths.(desktopRecoveryNetwork)
	if !ok {
		writeRouteByte(c, 'N')
		return
	}
	valid := recoveryAuthorization(n, b, func() bool { return f.ctx.Err() == nil && authorized() })
	if !valid() || !n.DesktopPathMatches(b.ip, b.key, fromDirect) {
		writeRouteByte(c, 'N')
		return
	}
	release, ok := f.holdPathReservation(b.ip, &desktopPathReservation{})
	if !ok {
		writeRouteByte(c, 'N')
		return
	}
	defer release()
	var tokens recoveryTokens
	for i := range tokens {
		if _, err := io.ReadFull(c, tokens[i][:]); err != nil {
			return
		}
	}
	pings, unregister := registerRecovery(n, b, fromDirect, tokens, false, valid)
	if unregister == nil {
		writeRouteByte(c, 'N')
		return
	}
	defer unregister()
	wait, cancel := context.WithCancel(f.ctx)
	var workers sync.WaitGroup
	proof := make(chan struct{}, len(pings))
	for _, ping := range pings {
		workers.Go(func() {
			if ping(wait, false) {
				proof <- struct{}{}
			}
		})
	}
	defer func() { cancel(); workers.Wait() }()
	if !writeRouteByte(c, 'A') {
		return
	}
	releaseSlot()
	for valid() {
		_ = c.SetDeadline(time.Now().Add(recoveryIdle))
		var next [1]byte
		if _, err := io.ReadFull(c, next[:]); err != nil || !valid() {
			return
		}
		switch next[0] {
		case 'H':
			// TCP can deliver an outstanding heartbeat over the new endpoint
			// immediately before S. Acknowledge liveness on the paired channel.
			if !writeRouteByte(c, 'I') {
				return
			}
		case 'S':
			timer := time.NewTimer(800 * time.Millisecond)
			select {
			case <-wait.Done():
				timer.Stop()
				return
			case <-timer.C:
				return
			case <-proof:
				timer.Stop()
			}
			if !valid() {
				return
			}
			acceptProvenPath(c, n, b, fromDirect, valid)
			return
		default:
			return
		}
	}
}

func acceptProvenPath(c net.Conn, n desktopRecoveryNetwork, b binding, fromDirect bool, valid func() bool) {
	finish, ok := n.BeginDesktopPathTrial(b.ip, b.key, fromDirect, true)
	if !ok {
		return
	}
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if !valid() || !writeRouteByte(c, 'T') || !routeByte(c, 'K') || !valid() {
		finish(false)
		return
	}
	if finish(true) {
		writeRouteByte(c, 'D')
	}
}

type desktopRouteRecovery struct {
	mu              sync.Mutex
	busy, switching bool
	next            time.Time
	selected        string
}

// Only the normal command loop consumes selected and emits a UI event. The
// health watcher itself can continue while the player's statistics are frozen.
func (r *desktopRouteRecovery) observe(ctx context.Context, n desktopRecoveryNetwork, b binding, current func() (bool, bool), video, valid, preferAdapter func() bool) (string, bool) {
	if r == nil || ctx.Err() != nil {
		return "", false
	}
	r.mu.Lock()
	selected := r.selected
	r.selected = ""
	if r.busy || time.Now().Before(r.next) {
		trying := r.switching
		r.mu.Unlock()
		return selected, trying
	}
	r.busy = true
	r.mu.Unlock()
	fromDirect, known := current()
	if !known {
		r.finished("", 2*time.Second)
		return selected, false
	}
	go func() {
		setSwitching := func() {
			r.mu.Lock()
			r.switching = true
			r.mu.Unlock()
		}
		changed, delay := recoverDesktopPath(ctx, n, b, fromDirect, video, valid, preferAdapter, setSwitching)
		result := ""
		if changed && ctx.Err() == nil {
			result = "direct"
			if fromDirect {
				result = "relay"
			}
		}
		r.finished(result, delay)
	}()
	return selected, false
}

func (r *desktopRouteRecovery) finished(selected string, delay time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.busy = false
	r.switching = false
	r.selected = selected
	r.next = time.Now().Add(delay)
}

func desktopPrimaryUnreachable(ctx context.Context, n desktopDialer, b binding) bool {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := make(chan bool, 2)
	probe := func() { answers <- desktopPeerAnswers(ctx, n, b) }
	go probe()
	second := time.NewTimer(recoveryProbeSpacing)
	defer second.Stop()
	for misses := 0; misses < 2; {
		select {
		case <-ctx.Done():
			return false
		case <-second.C:
			go probe()
		case answered := <-answers:
			if answered {
				return false
			}
			misses++
		}
	}
	return ctx.Err() == nil
}

// A healthy desktop keeps its original route. Normally video costs no extra
// probes. During a quiet screen, a fresh stream handshake distinguishes idle
// content from a failed connection without waiting for TCP retransmission.
func primaryRouteLost(ctx context.Context, c net.Conn, n desktopRecoveryNetwork, b binding, fromDirect bool, video, valid, preferAdapter func() bool) bool {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	nextHeartbeat := time.Now().Add(recoveryKeepalive)
	heartbeatTimeout := recoveryHeartbeatMax
	nextCheck := time.Now()
	var quietSince, nextIdle time.Time
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
		now := time.Now()
		if !now.Before(nextCheck) {
			if !valid() || !n.DesktopPathMatches(b.ip, b.key, fromDirect) {
				return false
			}
			nextCheck = now.Add(2 * time.Second)
		}
		if !now.Before(nextHeartbeat) {
			nextHeartbeat = now.Add(recoveryKeepalive)
			_ = c.SetDeadline(now.Add(heartbeatTimeout))
			if !writeRouteByte(c, 'H') || !routeByte(c, 'I') {
				// Also detect a one-way failure: video may still arrive even
				// when the return path for the keyboard has stopped working.
				if ctx.Err() != nil || !valid() {
					return false
				}
				if !preferAdapter() {
					if !desktopPrimaryUnreachable(ctx, n, b) {
						return false
					}
					if !preferAdapter() {
						return valid()
					}
				} else if desktopPeerAnswers(ctx, n, b) {
					return false
				}
				select {
				case <-ctx.Done():
					return false
				case <-time.After(1400 * time.Millisecond):
				}
				return valid() && !desktopPeerAnswers(ctx, n, b)
			}
			// Keep more time on a slow route but do not wait nearly a second
			// for a usually quick response when only the input direction dies.
			heartbeatTimeout = min(recoveryHeartbeatMax, max(recoveryHeartbeatMin, 3*time.Since(now)+100*time.Millisecond))
		}
		if video() {
			quietSince = time.Time{}
			continue
		}
		if quietSince.IsZero() {
			quietSince = now
		}
		// Give the proven physical backup for this pair its first chance.
		if preferAdapter() && now.Sub(quietSince) < 2200*time.Millisecond {
			continue
		}
		if now.Before(nextIdle) {
			continue
		}
		if !valid() {
			return false
		}
		if !desktopPrimaryUnreachable(ctx, n, b) || video() {
			nextIdle = time.Now().Add(500 * time.Millisecond)
			continue
		}
		if preferAdapter() && time.Since(quietSince) < 2200*time.Millisecond {
			continue
		}
		return valid()
	}
}

func recoverDesktopPath(ctx context.Context, n desktopRecoveryNetwork, b binding, fromDirect bool, video, valid, preferAdapter func() bool, switching func()) (bool, time.Duration) {
	const retry = 3 * time.Second
	if ctx.Err() != nil || !valid() {
		return false, retry
	}
	var tokens recoveryTokens
	for i := range tokens {
		rand.Read(tokens[i][:])
	}
	pings, unregister := registerRecovery(n, b, fromDirect, tokens, true, valid)
	if unregister == nil {
		return false, 5 * time.Second
	}
	defer unregister()
	var ticket [32]byte
	rand.Read(ticket[:])
	c, err := reservePathControl(ctx, n, b, fromDirect, tokens, ticket[:])
	fresh := err == nil
	if err == errFreshRecoveryUnsupported && valid() {
		// Older hosts do not recognize DDF2. They can still use the original
		// authenticated reservation protocol while the original path is healthy.
		c, err = reservePathControl(ctx, n, b, fromDirect, tokens, nil)
	}
	if err == io.EOF || err == errFreshRecoveryUnsupported {
		return false, time.Minute
	}
	if err != nil {
		return false, retry
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	if !primaryRouteLost(ctx, c, n, b, fromDirect, video, valid, preferAdapter) || ctx.Err() != nil || !valid() {
		return false, time.Second
	}
	switching()
	for _, ping := range pings {
		probe, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
		ok := ping(probe, true)
		cancel()
		if ok && valid() {
			if fresh {
				return promoteFreshPath(ctx, n, b, fromDirect, ticket, valid), time.Second
			}
			return promoteProvenPath(ctx, c, n, b, fromDirect, valid), time.Second
		}
		if ctx.Err() != nil || !valid() {
			break
		}
	}
	return false, retry
}

func reservePathControl(ctx context.Context, n desktopDialer, b binding, fromDirect bool, tokens recoveryTokens, ticket []byte) (net.Conn, error) {
	dial, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	c, err := n.DialContext(dial, "tcp", netip.AddrPortFrom(b.ip, desktopRoutePort()).String())
	cancel()
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	accepted := false
	defer func() {
		if !accepted {
			c.Close()
		}
	}()
	_ = c.SetDeadline(time.Now().Add(recoveryReply))
	request := [69]byte{'D', 'D', 'F', '1', 0}
	if len(ticket) != 0 {
		request[3] = '2'
	}
	if fromDirect {
		request[4] = 1
	}
	for i, pair := range tokens {
		copy(request[5+i*32:], pair[:])
	}
	payload := request[:]
	var answer [1]byte
	if len(ticket) != 0 {
		// Confirm that the host recognizes the header before sending any
		// credentials. Older hosts read the header only and close cleanly.
		if written, err := c.Write(request[:5]); err != nil || written != 5 {
			if err != nil {
				return nil, err
			}
			return nil, io.ErrShortWrite
		}
		if _, err := io.ReadFull(c, answer[:]); err != nil {
			if err == io.EOF {
				return nil, errFreshRecoveryUnsupported
			}
			return nil, err
		}
		if answer[0] != 'V' {
			return nil, errRouteUnavailable
		}
		payload = append(request[5:], ticket...)
	}
	if written, err := c.Write(payload); err != nil || written != len(payload) {
		if err != nil {
			return nil, err
		}
		return nil, io.ErrShortWrite
	}
	if _, err := io.ReadFull(c, answer[:]); err != nil {
		// V already confirmed fresh recovery support. A peer may have just
		// switched paths and still be releasing the previous reservation.
		if len(ticket) != 0 && errors.Is(err, io.EOF) {
			return nil, errRouteUnavailable
		}
		return nil, err
	}
	if answer[0] != 'A' {
		return nil, errRouteUnavailable
	}
	accepted = true
	return c, nil
}

func promoteProvenPath(ctx context.Context, c net.Conn, n desktopRecoveryNetwork, b binding, fromDirect bool, valid func() bool) bool {
	finish, ok := n.BeginDesktopPathTrial(b.ip, b.key, fromDirect, false)
	if !ok {
		return false
	}
	abort := func() bool { finish(false); return false }
	_ = c.SetDeadline(time.Now().Add(2500 * time.Millisecond))
	if !valid() || !writeRouteByte(c, 'S') {
		return abort()
	}
	var answer [1]byte
	if _, err := io.ReadFull(c, answer[:]); err != nil {
		return abort()
	}
	// A heartbeat can have one delayed acknowledgement outstanding.
	if answer[0] == 'I' {
		if _, err := io.ReadFull(c, answer[:]); err != nil {
			return abort()
		}
	}
	if answer[0] != 'T' || ctx.Err() != nil || !valid() || !writeRouteByte(c, 'K') || !routeByte(c, 'D') {
		return abort()
	}
	if ctx.Err() != nil || !valid() {
		return abort()
	}
	return finish(true)
}
