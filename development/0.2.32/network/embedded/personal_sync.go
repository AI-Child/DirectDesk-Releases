package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
)

const personalPort = 48018
const personalLimit = 512 << 10

var badPersonal = errors.New("invalid personal settings")
var aliasKey = regexp.MustCompile(`^alias-[0-9A-Za-z_.-]{1,128}$`)

type personalValue struct {
	Time  int64  `json:"time"`
	Value string `json:"value"`
}
type personalMap map[string]personalValue

func goodLabel(s string) bool {
	return len(utf16.Encode([]rune(s))) <= 40 && strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf) }) < 0
}
func decodePersonal(b []byte) (personalMap, error) {
	var m personalMap
	if len(b) > personalLimit || json.Unmarshal(b, &m) != nil || m == nil || len(m) > 2049 {
		return nil, badPersonal
	}
	for key, v := range m {
		if v.Time <= 0 || v.Time > time.Now().Add(5*time.Minute).UnixMilli() {
			return nil, badPersonal
		}
		if key != "profile" {
			if !aliasKey.MatchString(key) || !goodLabel(v.Value) {
				return nil, badPersonal
			}
			continue
		}
		var p struct {
			Nickname string `json:"nickname"`
			Avatar   string `json:"avatar"`
		}
		if json.Unmarshal([]byte(v.Value), &p) != nil || !goodLabel(p.Nickname) || strings.TrimSpace(p.Nickname) == "" {
			return nil, badPersonal
		}
		if p.Avatar != "" {
			raw, ok := strings.CutPrefix(p.Avatar, "data:image/jpeg;base64,")
			if !ok || len(raw) > 150000 {
				return nil, badPersonal
			}
			data, err := base64.StdEncoding.DecodeString(raw)
			if err != nil {
				return nil, badPersonal
			}
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
			if err != nil || cfg.Width > 160 || cfg.Height > 160 {
				return nil, badPersonal
			}
		}
	}
	return m, nil
}
func readPersonal(dir, name string) (personalMap, error) {
	f, e := os.Open(filepath.Join(dir, name))
	if os.IsNotExist(e) {
		return personalMap{}, nil
	}
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, personalLimit+1))
	if e != nil {
		return nil, e
	}
	return decodePersonal(b)
}
func mergePersonal(to, from personalMap) bool {
	changed := false
	for k, v := range from {
		old := to[k]
		if v.Time > old.Time || (v.Time == old.Time && v.Value > old.Value) {
			to[k] = v
			changed = true
		}
	}
	return changed
}

type personalReplica struct {
	dir string
	mu  sync.Mutex
}

func (p *personalReplica) snapshot(in personalMap) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	known, e := readPersonal(p.dir, "peers.json")
	if e != nil {
		return nil, e
	}
	own, e := readPersonal(p.dir, "mine.json")
	if e != nil {
		return nil, e
	}
	dirty := mergePersonal(known, in)
	// Compute the combined size before committing any received records.
	merged := personalMap{}
	mergePersonal(merged, known)
	mergePersonal(merged, own)
	out, e := json.Marshal(merged)
	if e != nil || len(out) > personalLimit {
		return nil, badPersonal
	}
	if dirty {
		if e = os.MkdirAll(p.dir, 0700); e != nil {
			return nil, e
		}
		f, e := os.CreateTemp(p.dir, ".incoming-*")
		if e != nil {
			return nil, e
		}
		defer os.Remove(f.Name())
		b, e := json.Marshal(known)
		if e == nil {
			_, e = f.Write(b)
		}
		if e == nil {
			e = f.Sync()
		}
		ce := f.Close()
		if e == nil {
			e = ce
		}
		if e != nil {
			return nil, e
		}
		if e = os.Rename(f.Name(), filepath.Join(p.dir, "peers.json")); e != nil {
			return nil, e
		}
	}
	return out, nil
}
func readPersonalFrame(c net.Conn) (personalMap, error) {
	var n uint32
	if binary.Read(c, binary.BigEndian, &n) != nil || n < 2 || n > personalLimit {
		return nil, badPersonal
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		return nil, err
	}
	return decodePersonal(b)
}
func writePersonalFrame(c net.Conn, b []byte) error {
	if e := binary.Write(c, binary.BigEndian, uint32(len(b))); e != nil {
		return e
	}
	_, e := io.Copy(c, bytes.NewReader(b))
	return e
}
func (p *personalReplica) serve(c net.Conn, allowed func() bool) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(4 * time.Second))
	if !allowed() {
		return
	}
	var digest [32]byte
	if _, err := io.ReadFull(c, digest[:]); err != nil {
		return
	}
	local, e := p.snapshot(nil)
	if e != nil {
		return
	}
	if sha256.Sum256(local) == digest {
		c.Write([]byte{0})
		return
	}
	if _, e = c.Write([]byte{1}); e != nil {
		return
	}
	m, e := readPersonalFrame(c)
	if e != nil || !allowed() {
		return
	}
	b, e := p.snapshot(m)
	if e == nil && allowed() {
		writePersonalFrame(c, b)
	}
}
func (p *personalReplica) exchange(ctx context.Context, n streamNetwork, ip netip.Addr, allowed func() bool) {
	if !allowed() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	c, e := n.DialContext(ctx, "tcp", netip.AddrPortFrom(ip, personalPort).String())
	if e != nil {
		return
	}
	defer c.Close()
	d, _ := ctx.Deadline()
	c.SetDeadline(d)
	b, e := p.snapshot(nil)
	if e != nil || !allowed() {
		return
	}
	digest := sha256.Sum256(b)
	if _, e = c.Write(digest[:]); e != nil {
		return
	}
	var diff [1]byte
	if _, e = io.ReadFull(c, diff[:]); e != nil || diff[0] != 1 || !allowed() || writePersonalFrame(c, b) != nil {
		return
	}
	in, e := readPersonalFrame(c)
	if e == nil && allowed() {
		p.snapshot(in)
	}
}
