package officialhy2

import (
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	panel "github.com/OxO-51888/V2node-HY2/api/v2board"
	"github.com/OxO-51888/V2node-HY2/common/counter"
	"github.com/OxO-51888/V2node-HY2/limiter"
	hyclient "github.com/apernet/hysteria/core/v2/client"
	"github.com/apernet/hysteria/core/v2/server"
	"go.uber.org/zap"
)

type deviceSocket struct{ net.PacketConn }

func (s deviceSocket) New(net.Addr) (net.PacketConn, error) { return s.PacketConn, nil }

func TestDeviceHY2Runtime(t *testing.T) {
	const tag = "device-fixture"
	users := []panel.UserInfo{{Id: 7, Uuid: "initial", DeviceLimit: 4}}
	limiter.Init()
	l := limiter.AddLimiter("hysteria2", tag, users, nil)
	defer limiter.DeleteLimiter(tag)
	auth := &Authenticator{tag: tag, limiter: l, users: map[string]int{"initial": 7}}
	h := &trafficLogger{tag: tag, tagPrefix: tag + "|", limiter: l, logger: zap.NewNop(), counter: counter.NewTrafficCounter()}
	manager := &Manager{nodes: map[string]*Node{tag: {auth: auth, traffic: h}}}
	cert := httptest.NewTLSServer(nil)
	cert.Close()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	srv, err := server.NewServer(&server.Config{Conn: conn, TLSConfig: server.TLSConfig{Certificates: cert.TLS.Certificates}, QUICConfig: server.QUICConfig{MaxIdleTimeout: 4 * time.Second}, Authenticator: auth, TrafficLogger: h})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve()
	defer srv.Close()

	dial := func(n int, uuid string, allow bool) (hyclient.Client, net.PacketConn) {
		t.Helper()
		pc, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.%d:0", n))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pc.Close() })
		cfg := &hyclient.Config{ServerAddr: conn.LocalAddr(), Auth: uuid, ConnFactory: deviceSocket{pc}, TLSConfig: hyclient.TLSConfig{InsecureSkipVerify: true}, QUICConfig: hyclient.QUICConfig{KeepAlivePeriod: 2 * time.Second}}
		client, _, err := hyclient.NewClient(cfg)
		if err == nil {
			t.Cleanup(func() { client.Close() })
		}
		if (err == nil) != allow {
			t.Fatalf("source %d: unexpected admission (accepted=%t)", n, err == nil)
		}
		return client, pc
	}
	wait := func(n int, timeout time.Duration) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for {
			got := len(l.Snapshot().Users[7].IPs)
			if got == n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected %d sources, got %d", n, got)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	first, _ := dial(2, "initial", true)
	dup, _ := dial(2, "initial", true)
	still, _ := dial(3, "initial", true)
	dial(4, "initial", true)
	_, lost := dial(5, "initial", true)
	wait(4, time.Second)
	dial(6, "initial", false)
	first.Close()
	dial(6, "initial", false)
	dup.Close()
	wait(3, time.Second)
	dial(6, "initial", true)
	wait(4, time.Second)
	start := time.Now()
	lost.Close()
	wait(3, 8*time.Second)
	s := l.Snapshot()
	if fmt.Sprint(s.Users[7].IPs) != "[127.0.0.3 127.0.0.4 127.0.0.6]" {
		t.Fatal("wrong idle connections expired")
	}
	t.Logf("abrupt disconnect released in %v with test idle timeout 4s", time.Since(start))
	origin, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer origin.Close()
	go func() {
		c, e := origin.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		io.Copy(c, c)
	}()
	stream, err := still.TCP(origin.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	stream.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err = stream.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	var buf [2]byte
	if _, err = io.ReadFull(stream, buf[:]); err != nil || string(buf[:]) != "ok" {
		t.Fatal("admitted client lost traffic after rejection")
	}
	if err = manager.DelUsers(tag, users); err != nil {
		t.Fatal(err)
	}
	wait(0, time.Second)
	next := []panel.UserInfo{{Id: 7, Uuid: "rotated", DeviceLimit: 4}}
	l.UpdateUser(tag, next, users, nil)
	if _, err = manager.AddUsers(tag, next); err != nil {
		t.Fatal(err)
	}
	dial(3, "initial", false)
	dial(3, "rotated", true)
	wait(1, time.Second)
	if l.Snapshot().Users[7].Generation != panel.DeviceGeneration("rotated") {
		t.Fatal("reset reused stale generation")
	}
}
