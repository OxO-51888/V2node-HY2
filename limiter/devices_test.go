package limiter

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"

	panel "github.com/OxO-51888/V2node-HY2/api/v2board"
)

func endpoint(ip string) func() net.Addr {
	addr := &net.UDPAddr{IP: net.ParseIP(ip), Port: 443}
	return func() net.Addr { return addr }
}

func TestDeviceReferenceAndGeneration(t *testing.T) {
	Init()
	users := []panel.UserInfo{{Id: 7, Uuid: "old", DeviceLimit: 4}, {Id: 8, Uuid: "neighbor", DeviceLimit: 1}}
	l := AddLimiter("hysteria2", "site", users, nil)
	defer DeleteLimiter("site")
	var kicked atomic.Int32
	open := func(uuid, ip string, uid int, allow bool) func() {
		t.Helper()
		release, ok := l.OpenDevice("site", uuid, uid, endpoint(ip), func() { kicked.Add(1) })
		if ok != allow {
			t.Fatalf("admission mismatch for %s", ip)
		}
		return release
	}
	first := open("old", "::ffff:192.0.2.1", 7, true)
	second := open("old", "192.0.2.1", 7, true)
	third := open("old", "2001:db8::1", 7, true)
	open("old", "192.0.2.2", 7, true)
	open("old", "192.0.2.3", 7, true)
	open("old", "192.0.2.4", 7, false)
	open("neighbor", "192.0.2.1", 8, true)
	open("neighbor", "192.0.2.2", 8, false)
	for i := 0; i < 5; i++ {
		s := l.Snapshot()
		if len(s.Users[7].IPs) != 4 || len(s.Users[8].IPs) != 1 {
			t.Fatal("idle heartbeat or shared IP lost an active user")
		}
		l.RefreshDevices(s, map[int]int{7: 4, 8: 1})
	}
	first()
	first()
	open("old", "192.0.2.4", 7, false)
	second()
	open("old", "192.0.2.4", 7, true)
	old := l.Snapshot()
	next := []panel.UserInfo{{Id: 7, Uuid: "NEW", DeviceLimit: 1}}
	// DelUsers revokes the live sessions before UpdateUser installs new credentials.
	l.RevokeUser("site|old")
	inBetween := l.Snapshot()
	l.UpdateUser("site", next, users[:1], nil)
	if kicked.Load() != 4 {
		t.Fatalf("closed %d connections", kicked.Load())
	}
	l.RefreshDevices(old, map[int]int{7: 9})
	l.RefreshDevices(inBetween, map[int]int{7: 4})
	open("old", "192.0.2.1", 7, false)
	release := open("NEW", "2001:db8::1", 7, true)
	third()
	s := l.Snapshot()
	if len(s.Users) != 2 || len(s.Users[7].IPs) != 1 || s.Users[7].Generation != panel.DeviceGeneration("NEW") || old.Users[7].Generation != panel.DeviceGeneration("old") {
		t.Fatal("stale release or relabelled generation")
	}
	release()
	if len(l.Snapshot().Users) != 1 {
		t.Fatal("wrong user released")
	}
}

func TestDeviceMigrationAndRemoteCount(t *testing.T) {
	Init()
	l := AddLimiter("hysteria2", "site", []panel.UserInfo{{Id: 1, Uuid: "user", DeviceLimit: 4}}, map[int]int{1: 3})
	defer DeleteLimiter("site")
	ip := "192.0.2.1"
	release, ok := l.OpenDevice("site", "user", 1, func() net.Addr { return endpoint(ip)() }, func() {})
	if !ok {
		t.Fatal("last slot rejected")
	}
	ip = "2001:db8::1"
	s := l.Snapshot()
	if len(s.Users[1].IPs) != 1 || s.Users[1].IPs[0] != ip {
		t.Fatal("migration did not follow live connection")
	}
	l.RefreshDevices(s, map[int]int{1: 4})
	if _, ok = l.OpenDevice("site", "user", 1, endpoint("192.0.2.1"), func() {}); ok {
		t.Fatal("exceeded remote and local total")
	}
	release()
	if _, ok = l.OpenDevice("site", "user", 1, endpoint("192.0.2.2"), func() {}); !ok {
		t.Fatal("stale total blocked immediate reuse")
	}
}

func TestDevicePeriodicAndUrgentReports(t *testing.T) {
	Init()
	const tag = "slot-timing"
	users := []panel.UserInfo{{Id: 7, Uuid: "user", DeviceLimit: 4}, {Id: 8, Uuid: "idle"}}
	l := AddLimiter("hysteria2", tag, users, nil)
	defer DeleteLimiter(tag)
	wake := func(want bool) {
		t.Helper()
		select {
		case <-l.DeviceChanges():
			if !want {
				t.Fatal("ordinary change bypassed heartbeat")
			}
		default:
			if want {
				t.Fatal("slot change did not request a refresh")
			}
		}
	}
	open := func(n int) func() {
		t.Helper()
		end, ok := l.OpenDevice(tag, "user", 7, endpoint(fmt.Sprintf("192.0.2.%d", n)), func() {})
		if !ok {
			t.Fatal("admission failed")
		}
		return end
	}
	for range 1000 {
		open(1)()
	}
	l.RevokeUser(tag + "|idle")
	wake(false)
	first, dup := open(1), open(1)
	open(2)
	open(3)
	wake(false)
	open(4)
	wake(true)
	inflight := l.Snapshot()
	first()
	wake(false)
	dup()
	wake(true)
	l.RefreshDevices(inflight, map[int]int{7: 4})
	open(5)
	wake(true)
	l.RevokeUser(tag + "|user")
	wake(true)
	if len(l.Snapshot().Users) != 0 {
		t.Fatal("revocation retained live slots")
	}
}

func TestDeviceConcurrentAdmission(t *testing.T) {
	Init()
	l := AddLimiter("hysteria2", "site", []panel.UserInfo{{Id: 1, Uuid: "u", DeviceLimit: 4}}, nil)
	defer DeleteLimiter("site")
	var wg sync.WaitGroup
	release := make(chan func(), 100)
	for i := 1; i <= 100; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			end, ok := l.OpenDevice("site", "u", 1, endpoint(fmt.Sprintf("192.0.2.%d", n)), func() {})
			if ok {
				release <- end
			}
			l.Snapshot()
		}(i)
	}
	wg.Wait()
	close(release)
	if len(release) != 4 {
		t.Fatalf("admitted %d sources", len(release))
	}
	for end := range release {
		end()
	}
	if len(l.Snapshot().Users) != 0 {
		t.Fatal("residual devices")
	}
}
