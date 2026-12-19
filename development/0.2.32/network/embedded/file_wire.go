package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// This service is reachable only on the authenticated userspace overlay.
// An offer identifies one file; the receiver selects its destination locally.
const sessionFilePort = 48014
const fileOfferTimeout = 2 * time.Minute
const fileOfferMagic = "DDF1"
const filePullMagic = "DDR1"

func validWireFileName(name string) bool {
	return len(name) > 0 && len(name) <= 1020 && utf8.ValidString(name) && !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ") &&
		!strings.ContainsAny(name, `<>:"/\|?*`) && strings.IndexFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) < 0
}

// The size is fixed before the offer. Digest and acknowledgement are sent only
// after that many bytes. A short read, change of size, or lost reply is an error.
func copyFileBytes(dst io.Writer, src io.Reader, c net.Conn, size int64, progress func(int64)) ([]byte, error) {
	hash := sha256.New()
	buffer := make([]byte, 64<<10)
	writer := io.MultiWriter(dst, hash)
	for done := int64(0); done < size; {
		_ = c.SetDeadline(time.Now().Add(45 * time.Second))
		chunk := buffer[:min(int64(len(buffer)), size-done)]
		if _, err := io.ReadFull(src, chunk); err != nil {
			return nil, err
		}
		if _, err := writer.Write(chunk); err != nil {
			return nil, err
		}
		done += int64(len(chunk))
		progress(done)
	}
	return hash.Sum(nil), nil
}

func writeFileOffer(c net.Conn, name string, size int64) error {
	header := []byte(fileOfferMagic)
	header = binary.BigEndian.AppendUint64(header, uint64(size))
	header = binary.BigEndian.AppendUint16(header, uint16(len(name)))
	_, err := c.Write(append(header, name...))
	return err
}

func readFileOffer(c net.Conn) (string, int64, error) {
	var magic [4]byte
	if _, err := io.ReadFull(c, magic[:]); err != nil || string(magic[:]) != fileOfferMagic {
		return "", 0, errors.New("文件信息无效。")
	}
	return readFileOfferBody(c)
}

func readFileOfferBody(c net.Conn) (string, int64, error) {
	var header [10]byte
	if _, err := io.ReadFull(c, header[:]); err != nil {
		return "", 0, err
	}
	size, length := int64(binary.BigEndian.Uint64(header[:8])), int(binary.BigEndian.Uint16(header[8:]))
	if size < 0 || length == 0 || length > 1020 {
		return "", 0, errors.New("文件信息无效。")
	}
	name := make([]byte, length)
	if _, err := io.ReadFull(c, name); err != nil || !validWireFileName(string(name)) {
		return "", 0, errors.New("文件名无效。")
	}
	return string(name), size, nil
}

func receiveFilePayload(dst io.Writer, c net.Conn, size int64, progress func(int64)) error {
	digest, err := copyFileBytes(dst, c, c, size, progress)
	if err != nil {
		return errors.New("文件接收中断。")
	}
	var expected [sha256.Size]byte
	if _, err = io.ReadFull(c, expected[:]); err != nil || subtle.ConstantTimeCompare(digest, expected[:]) != 1 {
		return errors.New("接收内容校验失败。")
	}
	return nil
}

func sendFileBytes(c net.Conn, f *os.File, name string, size int64, progress func(int64)) error {
	_ = c.SetDeadline(time.Now().Add(fileOfferTimeout + 10*time.Second))
	if err := writeFileOffer(c, name, size); err != nil {
		return errors.New("未能发送文件请求。")
	}
	if !routeByte(c, 'A') {
		return errors.New("对方未接受文件，或连接已断开。")
	}
	if !writeRouteByte(c, 'S') {
		return errors.New("接收连接已关闭。")
	}
	_ = c.SetDeadline(time.Now().Add(45 * time.Second))
	digest, err := copyFileBytes(c, f, c, size, progress)
	if err != nil {
		return errors.New("读取或发送文件中断。")
	}
	if info, e := f.Stat(); e != nil || info.Size() != size {
		return errors.New("发送期间文件大小改变，请重新选择。")
	}
	if _, err = c.Write(digest); err != nil || !routeByte(c, 'K') {
		return errors.New("未收到对方保存成功的回执。")
	}
	return nil
}

// Stop blocked I/O when the desktop session ends or the account binding changes.
func watchFileConnection(ctx context.Context, cancel context.CancelFunc, c net.Conn, authorized func() bool) func() {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !authorized() {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(done); stop(); c.Close() }
}
