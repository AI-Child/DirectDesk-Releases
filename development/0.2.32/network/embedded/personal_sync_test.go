package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type personalTestNetwork struct {
	streamNetwork
	address string
}

func (n personalTestNetwork) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, n.address)
}
func TestPersonalExchange(t *testing.T) {
	phone := &personalReplica{dir: t.TempDir()}
	home := &personalReplica{dir: t.TempDir()}
	office := &personalReplica{dir: t.TempDir()}
	save := func(p *personalReplica, m personalMap) {
		t.Helper()
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(p.dir, "mine.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	exchange := func(from, to *personalReplica, allowed bool) {
		t.Helper()
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			c, e := ln.Accept()
			if e == nil {
				to.serve(c, func() bool { return allowed })
			}
		}()
		from.exchange(context.Background(), personalTestNetwork{address: ln.Addr().String()}, netip.MustParseAddr("127.0.0.1"), func() bool { return true })
		<-done
	}
	now := time.Now().UnixMilli()
	var picture bytes.Buffer
	if err := jpeg.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	avatar := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(picture.Bytes())
	raw, _ := json.Marshal(map[string]string{"nickname": "小白", "avatar": avatar})
	profile := personalValue{now, string(raw)}
	save(phone, personalMap{"profile": profile, "alias-office": {now, "办公室电脑"}})
	save(home, personalMap{"alias-home": {now, "家里的电脑"}})
	exchange(phone, office, false)
	if _, err := os.Stat(filepath.Join(office.dir, "peers.json")); !os.IsNotExist(err) {
		t.Fatal("unauthorized exchange wrote data")
	}
	exchange(phone, home, true)
	exchange(office, home, true)
	expect := func(p *personalReplica, key string, want personalValue) {
		t.Helper()
		b, e := p.snapshot(nil)
		if e != nil {
			t.Fatal(e)
		}
		m, e := decodePersonal(b)
		if e != nil || m[key] != want {
			t.Fatalf("different %s", key)
		}
	}
	for _, p := range []*personalReplica{phone, home, office} {
		expect(p, "profile", profile)
		expect(p, "alias-office", personalValue{now, "办公室电脑"})
		expect(p, "alias-home", personalValue{now, "家里的电脑"})
	}
	save(office, personalMap{"alias-office": {now + 1, ""}})
	exchange(office, home, true)
	exchange(phone, home, true)
	exchange(phone, home, true)
	expect(phone, "alias-office", personalValue{now + 1, ""})
	expect(phone, "profile", profile)
	expect(&personalReplica{dir: office.dir}, "alias-home", personalValue{now, "家里的电脑"})
}
