package main

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type personalMesh struct {
	replica personalReplica
	engine  interface {
		streamNetwork
		IdentityForIP(netip.Addr) (string, string, bool)
	}
	listener net.Listener
	cancel   context.CancelFunc
	ctx      context.Context
	mu       sync.RWMutex
	keys     map[netip.Addr]string
	until    time.Time
	outgoing chan struct{}
	incoming chan struct{}
}

func (m *personalMesh) allowed(ip netip.Addr) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.ctx.Err() != nil || !time.Now().Before(m.until) || m.keys[ip] == "" {
		return false
	}
	key, _, ok := m.engine.IdentityForIP(ip)
	return ok && key == m.keys[ip]
}
func (l *link) refreshPersonal(bindings map[string]binding, deadline time.Time) {
	if l.personal == nil {
		root, e := os.UserCacheDir()
		if e != nil {
			return
		}
		sock, e := l.client.ListenTCP(netip.AddrPortFrom(l.self, personalPort).String())
		if e != nil {
			return
		}
		ctx, cancel := context.WithCancel(l.ctx)
		m := &personalMesh{replica: personalReplica{dir: filepath.Join(root, "DirectDesk", "personal", l.accountScope(l.token.Owner))},
			ctx: ctx, cancel: cancel, listener: sock, engine: l.client, outgoing: make(chan struct{}, 4), incoming: make(chan struct{}, 4)}
		l.personal = m
		go func() {
			for {
				c, e := sock.Accept()
				if e != nil {
					return
				}
				ap, e := netip.ParseAddrPort(c.RemoteAddr().String())
				if e != nil || !m.allowed(ap.Addr()) {
					c.Close()
					continue
				}
				select {
				case m.incoming <- struct{}{}:
					go func() {
						defer func() { <-m.incoming }()
						m.replica.serve(c, func() bool { return m.allowed(ap.Addr()) })
					}()
				default:
					c.Close()
				}
			}
		}()
	}
	m := l.personal
	keys := map[netip.Addr]string{}
	for _, b := range bindings {
		keys[b.ip] = b.key
	}
	m.mu.Lock()
	m.keys = keys
	m.until = deadline
	m.mu.Unlock()
	for ip := range keys {
		select {
		case m.outgoing <- struct{}{}:
			go func() {
				defer func() { <-m.outgoing }()
				m.replica.exchange(m.ctx, m.engine, ip, func() bool { return m.allowed(ip) })
			}()
		default:
			return
		}
	}
}
func (l *link) stopPersonal() {
	if l.personal != nil {
		l.personal.cancel()
		l.personal.listener.Close()
		l.personal = nil
	}
}
