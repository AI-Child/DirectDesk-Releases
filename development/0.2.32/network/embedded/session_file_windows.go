package main

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type fileJob struct {
	id, peer, name string
	size           int64
	incoming       bool
	save           chan string
	stop           context.CancelFunc
	ctx            context.Context
	hosted         *hostedFile
}

type hostedFile struct {
	host *streamForwarder
	peer binding
	file *os.File
}

type fileTransfers struct {
	mu      sync.Mutex
	pulling map[string]struct{}
	active  map[string]*fileJob
}

func (t *fileTransfers) start(parent context.Context, peer, name string, size int64, incoming bool, hosted *hostedFile) *fileJob {
	t.mu.Lock()
	defer t.mu.Unlock()
	if parent.Err() != nil || len(t.active) >= 8 {
		return nil
	}
	for _, other := range t.active {
		if other.incoming == incoming && other.peer == peer {
			return nil
		}
	}
	ctx, stop := context.WithCancel(parent)
	j := &fileJob{id: rand.Text(), peer: peer, name: name, size: size, incoming: incoming, ctx: ctx, stop: stop, save: make(chan string, 1), hosted: hosted}
	if t.active == nil {
		t.active = make(map[string]*fileJob)
	}
	t.active[j.id] = j
	return j
}

func (t *fileTransfers) beginPull(peer string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, active := t.pulling[peer]; active || len(t.active) >= 8 {
		return false
	}
	for _, job := range t.active {
		if job.peer == peer && job.incoming {
			return false
		}
	}
	if t.pulling == nil {
		t.pulling = make(map[string]struct{})
	}
	t.pulling[peer] = struct{}{}
	return true
}

func (t *fileTransfers) endPull(peer string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.pulling, peer)
}

func (t *fileTransfers) takeHosted(id string, host *streamForwarder, peer binding) (*fileJob, *hostedFile) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, j := range t.active {
		pending := j.hosted
		if pending != nil && j.peer == id && pending.host == host && pending.peer == peer && j.ctx.Err() == nil {
			j.hosted = nil
			return j, pending
		}
	}
	return nil, nil
}

func (t *fileTransfers) retractHosted(j *fileJob) *hostedFile {
	t.mu.Lock()
	defer t.mu.Unlock()
	pending := j.hosted
	j.hosted = nil
	return pending
}

func (t *fileTransfers) finish(j *fileJob) {
	j.stop()
	t.mu.Lock()
	delete(t.active, j.id)
	t.mu.Unlock()
}

func (t *fileTransfers) decide(id, path string, cancel bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	j := t.active[id]
	if j == nil {
		return
	}
	if cancel {
		j.stop()
		return
	}
	if j.incoming && filepath.IsAbs(path) {
		select {
		case j.save <- path:
		default:
		}
	}
}

func fileNameOK(name string) bool {
	stem, _, _ := strings.Cut(name, ".")
	if stem != "" && !filepath.IsLocal(strings.TrimRight(stem, " ")) {
		return false
	}
	return validWireFileName(name) && filepath.IsLocal(name) && filepath.Base(name) == name
}

func (j *fileJob) event(kind string) response {
	return response{Kind: kind, ID: j.peer, TransferID: j.id, FileName: j.name, FileSize: j.size}
}

func (l *link) finishFile(j *fileJob, err error) {
	r := j.event("fileResult")
	if err != nil {
		r.Message = err.Error()
	} else {
		r.Code = "ok"
	}
	l.files.finish(j)
	l.emit(r)
}

func (l *link) fileProgress(j *fileJob) func(int64) {
	var last time.Time
	return func(n int64) {
		if n != j.size && time.Since(last) < 500*time.Millisecond {
			return
		}
		last = time.Now()
		r := j.event("fileProgress")
		r.Transferred = n
		l.emit(r)
	}
}

func receiveFileBytes(ctx context.Context, c net.Conn, ready <-chan bool, path string, size int64, authorized func() bool, progress func(int64)) error {
	if !filepath.IsAbs(path) || !fileNameOK(filepath.Base(path)) {
		return errors.New("请在本机选择有效的保存路径。")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("此名称已经存在或不可用，请选择新名称。")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".directdesk-*.partial")
	if err != nil {
		return errors.New("无法在所选文件夹创建文件。")
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if !authorized() || ctx.Err() != nil || !writeRouteByte(c, 'A') {
		return errors.New("连接已结束。")
	}
	_ = c.SetDeadline(time.Now().Add(45 * time.Second))
	select {
	case started := <-ready:
		if !started {
			return errors.New("发送端已断开。")
		}
	case <-ctx.Done():
		return errors.New("文件接收已取消。")
	}
	if err := receiveFilePayload(f, c, size, progress); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return errors.New("无法保存完整文件。")
	}
	if err := f.Close(); err != nil {
		return errors.New("无法保存完整文件。")
	}
	if ctx.Err() != nil || !authorized() {
		return errors.New("接入权限已失效。")
	}
	from, e1 := syscall.UTF16PtrFromString(f.Name())
	to, e2 := syscall.UTF16PtrFromString(path)
	if e1 != nil || e2 != nil || syscall.MoveFile(from, to) != nil {
		return errors.New("无法保存，目标名称可能已存在。")
	}
	_ = writeRouteByte(c, 'K')
	return nil
}

func (l *link) sendSelectedFile(cmd command) {
	session, ok := l.viewers[cmd.ID]
	if !ok || l.client == nil || !filepath.IsAbs(cmd.Path) {
		l.emit(response{Kind: "fileResult", ID: cmd.ID, Message: "当前设备会话不可用。"})
		return
	}
	valid := func() bool {
		alias, ok := l.sourceFor(session.peer.ip)
		return ok && alias == session.peer.alias && session.forwarder.ctx.Err() == nil
	}
	l.sendFileTo(l.client, session, cmd, valid)
}

func (l *link) sendFileTo(network streamNetwork, session controllerSession, cmd command, valid func() bool) {
	reject := func(msg string) { l.emit(response{Kind: "fileResult", ID: cmd.ID, Message: msg}) }
	if !valid() {
		reject("所选设备已断开。")
		return
	}
	f, err := os.Open(cmd.Path)
	if err != nil {
		reject("无法打开选中的文件。")
		return
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !fileNameOK(info.Name()) {
		f.Close()
		reject("请选择普通文件。")
		return
	}
	j := l.files.start(session.forwarder.ctx, cmd.ID, info.Name(), info.Size(), false, nil)
	if j == nil {
		f.Close()
		reject("这台设备已有文件正在发送。")
		return
	}
	l.emit(j.event("fileSending"))
	go func() {
		defer f.Close()
		dial, cancel := context.WithTimeout(j.ctx, 6*time.Second)
		c, err := network.DialContext(dial, "tcp", netip.AddrPortFrom(session.peer.ip, sessionFilePort).String())
		cancel()
		if err != nil {
			l.finishFile(j, errors.New("连不到对方的文件接收端，请确认双方版本支持会话传文件。"))
			return
		}
		defer watchFileConnection(j.ctx, j.stop, c, valid)()
		if !valid() {
			l.finishFile(j, errors.New("所选设备已断开。"))
			return
		}
		l.finishFile(j, sendFileBytes(c, f, j.name, j.size, l.fileProgress(j)))
	}()
}

// While this PC is being viewed, the viewer may pull only the file selected
// for that exact peer and sharing session.
func (l *link) queueHostedFile(cmd command) {
	reject := func(message string) { l.emit(response{Kind: "fileResult", ID: cmd.ID, Message: message}) }
	host := l.host
	l.mu.RLock()
	peer, known := l.bindings[cmd.ID]
	l.mu.RUnlock()
	if host == nil || !known || !host.hasVideoFrom(peer.ip) || !host.matches(peer.ip, peer.alias) || !filepath.IsAbs(cmd.Path) {
		reject("只有正在查看本机桌面的设备可以接收文件。")
		return
	}
	f, err := os.Open(cmd.Path)
	if err != nil {
		reject("无法打开选中的文件。")
		return
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !fileNameOK(info.Name()) {
		f.Close()
		reject("请选择普通文件。")
		return
	}
	j := l.files.start(host.ctx, cmd.ID, info.Name(), info.Size(), false, &hostedFile{host: host, peer: peer, file: f})
	if j == nil {
		f.Close()
		reject("这台设备已有文件正在发送，或连接已结束。")
		return
	}
	l.emit(j.event("hostFileSending"))
	go func() {
		deadline := time.NewTimer(fileOfferTimeout)
		defer deadline.Stop()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-deadline.C:
				if pending := l.files.retractHosted(j); pending != nil {
					pending.file.Close()
					l.finishFile(j, errors.New("接收请求已过期，请确认对方在远控窗口。"))
				}
				return
			case <-j.ctx.Done():
				if pending := l.files.retractHosted(j); pending != nil {
					pending.file.Close()
					l.finishFile(j, errors.New("文件发送已取消或会话已结束。"))
				}
				return
			case <-tick.C:
				if !host.hasVideoFrom(peer.ip) || !host.matches(peer.ip, peer.alias) {
					j.stop()
				}
			}
		}
	}()
}

func (l *link) serveHostedFile(host *streamForwarder, peer binding, id string, c net.Conn, valid func() bool) {
	j, pending := l.files.takeHosted(id, host, peer)
	if j == nil {
		writeRouteByte(c, 'N')
		return
	}
	defer pending.file.Close()
	defer watchFileConnection(j.ctx, j.stop, c, valid)()
	if !valid() || !writeRouteByte(c, 'F') {
		l.finishFile(j, errors.New("所选设备已断开。"))
		return
	}
	l.finishFile(j, sendFileBytes(c, pending.file, j.name, j.size, l.fileProgress(j)))
}

func (l *link) watchViewerFiles(network streamNetwork, session controllerSession, id string) {
	f := session.forwarder
	valid := func() bool {
		if f.ctx.Err() != nil || f.lastVideo.Load() <= 0 || f.directoryPending.Load() {
			return false
		}
		alias, ok := l.sourceFor(session.peer.ip)
		return ok && alias == session.peer.alias
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-tick.C:
			if valid() {
				l.pollViewerFile(f.ctx, network, session.peer.ip, id, valid)
			}
		}
	}
}

// Pull only through the authenticated bridge of an active viewer. Both
// directions share the same receiver, save dialog and end-of-session checks.
func (l *link) pollViewerFile(ctx context.Context, network streamNetwork, remote netip.Addr, id string, valid func() bool) {
	if !l.files.beginPull(id) {
		return
	}
	defer l.files.endPull(id)
	if ctx.Err() != nil || !valid() {
		return
	}
	dial, stop := context.WithTimeout(ctx, 4*time.Second)
	c, err := network.DialContext(dial, "tcp", netip.AddrPortFrom(remote, sessionFilePort).String())
	stop()
	if err != nil {
		return
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if ctx.Err() != nil || !valid() {
		return
	}
	if _, err := io.WriteString(c, filePullMagic); err != nil || !routeByte(c, 'F') {
		return
	}
	name, size, err := readFileOffer(c)
	if err == nil && fileNameOK(name) && valid() {
		l.acceptOfferedFile(ctx, id, "viewerFileOffer", c, name, size, valid)
	}
}

func (l *link) listenForFiles(network streamNetwork, host *streamForwarder) {
	if _, ok := network.(desktopPathNetwork); !ok {
		return
	}
	addr := netip.AddrPortFrom(l.self, sessionFilePort)
	ln, err := network.ListenTCP(addr.String())
	if err != nil {
		return
	}
	if streamAddr(ln.Addr()) != addr {
		ln.Close()
		return
	}
	host.mu.Lock()
	if host.ctx.Err() != nil {
		host.mu.Unlock()
		ln.Close()
		return
	}
	host.resources[ln] = true
	host.listeners++
	host.mu.Unlock()
	go func() {
		defer ln.Close()
		slots := make(chan struct{}, 4)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
				if !host.track(c) {
					<-slots
					continue
				}
				go func() { defer func() { <-slots }(); defer host.release(c); l.receiveSelectedFile(host, c) }()
			default:
				c.Close()
			}
		}
	}()
}

func (l *link) receiveSelectedFile(host *streamForwarder, c net.Conn) {
	defer c.Close()
	ip := streamAddr(c.RemoteAddr()).Addr()
	alias, ok := host.sourceFor(ip)
	if !ok {
		return
	}
	valid := func() bool { return host.hasVideoFrom(ip) && host.matches(ip, alias) }
	if !valid() {
		return
	}
	l.mu.RLock()
	var id string
	var peer binding
	for device, b := range l.bindings {
		if b.ip == ip && b.alias == alias {
			id = device
			peer = b
			break
		}
	}
	l.mu.RUnlock()
	if id == "" {
		return
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	var header [4]byte
	if _, err := io.ReadFull(c, header[:]); err != nil || !valid() {
		return
	}
	if string(header[:]) == filePullMagic {
		l.serveHostedFile(host, peer, id, c, valid)
		return
	}
	if string(header[:]) != fileOfferMagic {
		return
	}
	name, size, err := readFileOfferBody(c)
	if err != nil || !fileNameOK(name) || !valid() {
		return
	}
	l.acceptOfferedFile(host.ctx, id, "fileOffer", c, name, size, valid)
}

func (l *link) acceptOfferedFile(ctx context.Context, id, event string, c net.Conn, name string, size int64, valid func() bool) {
	j := l.files.start(ctx, id, name, size, true, nil)
	if j == nil {
		return
	}
	defer watchFileConnection(j.ctx, j.stop, c, valid)()
	_ = c.SetDeadline(time.Now().Add(fileOfferTimeout + 5*time.Second))
	ready := make(chan bool, 1)
	go func() { ready <- routeByte(c, 'S') }()
	l.emit(j.event(event))
	timer := time.NewTimer(fileOfferTimeout)
	defer timer.Stop()
	var err error
	select {
	case path := <-j.save:
		err = receiveFileBytes(j.ctx, c, ready, path, size, valid, l.fileProgress(j))
	case <-ready:
		err = errors.New("发送端已取消或文件请求无效。")
	case <-j.ctx.Done():
		err = errors.New("文件接收已取消。")
	case <-timer.C:
		err = errors.New("接收请求已过期。")
	}
	l.finishFile(j, err)
}
