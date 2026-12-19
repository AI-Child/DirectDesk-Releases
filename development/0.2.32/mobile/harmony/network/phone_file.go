package main

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type phoneFileTransfer struct {
	id          string
	cancel      context.CancelFunc
	size        int64
	transferred atomic.Int64
}

var phoneFiles struct {
	sync.Mutex
	active *phoneFileTransfer
}

func sendPhoneFile(id string, descriptor int, name string) error {
	if !validWireFileName(name) {
		return errors.New("请选择有效的文件名。")
	}
	// The picker owns the original descriptor. Keep our own reference for the send.
	fd, err := syscall.Dup(descriptor)
	if err != nil {
		return errors.New("无法读取所选文件。")
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 0 {
		return errors.New("请选择保存在本机的普通文件。")
	}
	if _, err = f.Seek(0, 0); err != nil {
		return errors.New("无法读取所选文件。")
	}

	phone.Lock()
	a := phone.current
	if a == nil || a.selected != id || a.route == nil || a.grant.current() == nil {
		phone.Unlock()
		return errors.New("请先连接要接收文件的电脑。")
	}
	route, key := a.route, a.key
	phone.Unlock()
	phoneFiles.Lock()
	if phoneFiles.active != nil {
		phoneFiles.Unlock()
		return errors.New("已有文件正在发送。")
	}
	ctx, cancel := context.WithCancel(route.ctx)
	transfer := &phoneFileTransfer{id: id, cancel: cancel, size: info.Size()}
	phoneFiles.active = transfer
	phoneFiles.Unlock()
	defer func() {
		cancel()
		phoneFiles.Lock()
		phoneFiles.active = nil
		phoneFiles.Unlock()
	}()

	authorized := func() bool {
		if route.ctx.Err() != nil || a.grant.current() == nil || route.lastVideo.Load() <= 0 {
			return false
		}
		liveKey, _, ok := a.engine.IdentityForIP(route.target)
		return ok && liveKey == key
	}
	verify, stop := context.WithTimeout(ctx, 6*time.Second)
	b, err := a.target(verify, id)
	stop()
	if err != nil || b.ip != route.target || b.key != key || !authorized() {
		return errors.New("远程桌面已断开或设备授权失效。")
	}
	dial, stop := context.WithTimeout(ctx, 6*time.Second)
	conn, err := a.engine.DialContext(dial, "tcp", netip.AddrPortFrom(b.ip, sessionFilePort).String())
	stop()
	if err != nil {
		return errors.New("连不到文件接收端，请确认电脑已开启会话传文件。")
	}
	defer watchFileConnection(ctx, cancel, conn, authorized)()
	if ctx.Err() != nil || !authorized() {
		return errors.New("远程桌面已断开或设备授权失效。")
	}
	err = sendFileBytes(conn, f, name, info.Size(), transfer.transferred.Store)
	if err != nil && ctx.Err() != nil {
		return errors.New("文件发送已取消。")
	}
	return err
}

func phoneFileStatus(id string) string {
	phoneFiles.Lock()
	defer phoneFiles.Unlock()
	if transfer := phoneFiles.active; transfer != nil && transfer.id == id {
		return strconv.FormatInt(transfer.transferred.Load(), 10) + "/" + strconv.FormatInt(transfer.size, 10)
	}
	return ""
}

func cancelPhoneFile(id string) {
	phoneFiles.Lock()
	defer phoneFiles.Unlock()
	if transfer := phoneFiles.active; transfer != nil && transfer.id == id {
		transfer.cancel()
	}
}
