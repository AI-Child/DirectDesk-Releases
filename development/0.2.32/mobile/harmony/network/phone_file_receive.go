package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"sync"
	"time"
)

type inboundPhoneOffer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type inboundPhoneTransfer struct {
	offer      inboundPhoneOffer
	endpoint   string
	dir        string
	ctx        context.Context
	cancel     context.CancelFunc
	timeout    *time.Timer
	accepted   bool
	conn       net.Conn
	authorized func() bool
	close      func()
}

var phoneInbox struct {
	sync.Mutex
	polling bool
	pending *inboundPhoneTransfer
}

func pollPhoneFile(peerID string) string {
	phone.Lock()
	a := phone.current
	if a == nil || a.selected != peerID || a.route == nil || a.grant.current() == nil {
		phone.Unlock()
		return ""
	}
	route, key := a.route, a.key
	phone.Unlock()
	authorized := func() bool {
		if route.ctx.Err() != nil || a.grant.current() == nil || route.lastVideo.Load() <= 0 {
			return false
		}
		actual, _, ok := a.engine.IdentityForIP(route.target)
		return ok && actual == key
	}
	if !authorized() {
		return ""
	}

	phoneInbox.Lock()
	if phoneInbox.polling || phoneInbox.pending != nil {
		phoneInbox.Unlock()
		return ""
	}
	phoneInbox.polling = true
	phoneInbox.Unlock()
	defer func() {
		phoneInbox.Lock()
		phoneInbox.polling = false
		phoneInbox.Unlock()
	}()

	dial, stop := context.WithTimeout(route.ctx, 4*time.Second)
	conn, err := a.engine.DialContext(dial, "tcp", netip.AddrPortFrom(route.target, sessionFilePort).String())
	stop()
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithCancel(route.ctx)
	closeConn := watchFileConnection(ctx, cancel, conn, authorized)
	disown := false
	defer func() {
		if !disown {
			cancel()
			closeConn()
		}
	}()
	if ctx.Err() != nil || !authorized() {
		return ""
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, filePullMagic); err != nil || !routeByte(conn, 'F') {
		return ""
	}
	name, size, err := readFileOffer(conn)
	if err != nil || ctx.Err() != nil || !authorized() || filepath.Base(name) != name || !filepath.IsLocal(name) {
		return ""
	}
	_ = conn.SetDeadline(time.Now().Add(fileOfferTimeout))
	p := &inboundPhoneTransfer{
		offer: inboundPhoneOffer{ID: rand.Text(), Name: name, Size: size}, endpoint: peerID, dir: a.dir,
		ctx: ctx, cancel: cancel, conn: conn, authorized: authorized, close: closeConn,
	}
	phoneInbox.Lock()
	phoneInbox.pending = p
	p.timeout = time.AfterFunc(fileOfferTimeout, func() { declinePhoneFile(peerID, p.offer.ID) })
	phoneInbox.Unlock()
	context.AfterFunc(ctx, func() { declinePhoneFile(peerID, p.offer.ID) })
	disown = true
	data, _ := json.Marshal(p.offer)
	return string(data)
}

func takePhoneFile(peerID, offerID string, accept bool) *inboundPhoneTransfer {
	phoneInbox.Lock()
	defer phoneInbox.Unlock()
	p := phoneInbox.pending
	if p == nil || p.endpoint != peerID || p.offer.ID != offerID || p.accepted {
		return nil
	}
	p.timeout.Stop()
	if accept {
		p.accepted = true
	} else {
		phoneInbox.pending = nil
	}
	return p
}

func declinePhoneFile(peerID, offerID string) {
	if p := takePhoneFile(peerID, offerID, false); p != nil {
		p.cancel()
		p.close()
	}
}

func receivePhoneFile(peerID, offerID string) (string, error) {
	p := takePhoneFile(peerID, offerID, true)
	if p == nil {
		return "", errors.New("接收请求已过期。")
	}
	defer p.cancel()
	defer p.close()
	defer func() {
		phoneInbox.Lock()
		phoneInbox.pending = nil
		phoneInbox.Unlock()
	}()

	return receiveFileIntoInbox(p.ctx, p.conn, filepath.Join(p.dir, "received"), p.offer.Name, p.offer.Size, p.authorized)
}
