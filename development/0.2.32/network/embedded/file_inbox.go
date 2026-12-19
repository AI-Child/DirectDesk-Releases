package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Each receipt gets its own private directory. A duplicate file name never
// replaces earlier files, and the final name is exposed only after validation.
func receiveFileIntoInbox(ctx context.Context, conn net.Conn, root, name string, size int64, authorized func() bool) (string, error) {
	if !filepath.IsAbs(root) || !validWireFileName(name) || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return "", errors.New("无效的接收文件。")
	}
	if ctx.Err() != nil || !authorized() {
		return "", errors.New("远程会话已结束。")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", errors.New("无法打开本机接收目录。")
	}
	const incomplete = ".incoming-"
	dir, err := os.MkdirTemp(root, incomplete)
	if err != nil {
		return "", errors.New("无法创建本机文件。")
	}
	saved := false
	defer func() {
		if !saved {
			os.Remove(dir)
		}
	}()
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", errors.New("无法创建本机文件。")
	}
	defer os.Remove(path)
	defer f.Close()

	if ctx.Err() != nil || !authorized() || !writeRouteByte(conn, 'A') {
		return "", errors.New("远程会话已结束。")
	}
	_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	if !routeByte(conn, 'S') {
		return "", errors.New("发送设备已断开。")
	}
	if err = receiveFilePayload(f, conn, size, func(int64) {}); err != nil {
		return "", err
	}
	if err = f.Sync(); err != nil {
		return "", errors.New("无法保存完整文件。")
	}
	if err = f.Close(); err != nil {
		return "", errors.New("无法保存完整文件。")
	}
	if ctx.Err() != nil || !authorized() {
		return "", errors.New("远程会话已结束。")
	}
	target := filepath.Join(root, "file-"+strings.TrimPrefix(filepath.Base(dir), incomplete))
	if err = os.Rename(dir, target); err != nil {
		return "", errors.New("无法保存完整文件。")
	}
	saved = true
	_ = writeRouteByte(conn, 'K')
	return filepath.Join(target, name), nil
}
