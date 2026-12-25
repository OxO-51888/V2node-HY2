package node

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	panel "github.com/OxO-51888/V2node-HY2/api/v2board"
	"github.com/OxO-51888/V2node-HY2/conf"
	"github.com/OxO-51888/V2node-HY2/core"
	"github.com/OxO-51888/V2node-HY2/limiter"
)

func TestDeviceSnapshotSixSites(t *testing.T) {
	limiter.Init()
	users := []panel.UserInfo{{Id: 7, Uuid: "initial", DeviceLimit: 1}}
	var sites []*Controller
	var posts []chan string
	var ends []func()
	resume := make(chan struct{})
	for i := range 6 {
		tag := fmt.Sprintf("fixture-%d", i)
		received := make(chan string, 16)
		posts = append(posts, received)
		var writing, count atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-V2node-Contract", "hy2-1")
			if r.URL.Path != "/api/v2/server/hy2/alive" {
				t.Error("unexpected route")
				w.WriteHeader(404)
				return
			}
			if r.Method == "GET" {
				if i == 5 {
					io.WriteString(w, `{"alive":{}}`)
					return
				}
				if i == 0 && count.Load() == 1 {
					io.WriteString(w, `{"alive":{"7":5},"alive_version":2}`)
					return
				}
				io.WriteString(w, `{"alive":{},"alive_version":2}`)
				return
			}
			if writing.Add(1) != 1 {
				t.Error("concurrent writers")
			}
			defer writing.Add(-1)
			n := count.Add(1)
			body, _ := io.ReadAll(r.Body)
			select {
			case received <- string(body):
			case <-r.Context().Done():
				return
			}
			if n == 1 {
				switch i {
				case 0:
					select {
					case <-resume:
					case <-r.Context().Done():
						return
					}
				case 1:
					<-r.Context().Done()
					return
				}
			}
			io.WriteString(w, `{"accepted":true}`)
		}))
		t.Cleanup(srv.Close)
		timeout := 10
		if i == 1 {
			timeout = 1
		}
		api, err := panel.New(&conf.NodeConfig{APIHost: srv.URL, NodeID: 1, Key: "fixture", Timeout: timeout, StateDirectory: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		l := limiter.AddLimiter("hysteria2", tag, users, nil)
		c := &Controller{apiClient: api, limiter: l, tag: tag, server: &core.V2Core{ReloadCh: make(chan struct{}, 1)}, info: &panel.NodeInfo{Tag: tag, PullInterval: time.Hour, PushInterval: time.Hour, Common: &panel.CommonNode{}}}
		sites = append(sites, c)
		t.Cleanup(func() {
			c.cancelTasks()
			for _, task := range c.tasks() {
				if task != nil {
					task.Close()
				}
			}
			limiter.DeleteLimiter(tag)
		})
		end, ok := l.OpenDevice(tag, "initial", 7, func() net.Addr { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1)} }, func() {})
		if !ok {
			t.Fatal("initial admission failed")
		}
		ends = append(ends, end)
		<-l.DeviceChanges()
		c.startTasks(c.info)
	}
	expect := func(i int, want string, limit time.Duration) {
		t.Helper()
		select {
		case got := <-posts[i]:
			if got != want {
				t.Fatalf("site %d: unexpected snapshot", i)
			}
		case <-time.After(limit):
			t.Fatalf("site %d: no snapshot in %v", i, limit)
		}
	}
	payload := func(uuid, ip string) string {
		return fmt.Sprintf(`{"7":{"ips":["%s"],"generation":"%s"}}`, ip, panel.DeviceGeneration(uuid))
	}
	for i := range 5 {
		expect(i, payload("initial", "192.0.2.1"), 2*time.Second)
	}
	expect(5, `{"7":["192.0.2.1"]}`, 2*time.Second)
	old := sites[0]
	old.limiter.UpdateUser(old.tag, []panel.UserInfo{{Id: 7, Uuid: "rotated", DeviceLimit: 1}}, users, nil)
	open := func() (func(), bool) {
		return old.limiter.OpenDevice(old.tag, "rotated", 7, func() net.Addr { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 2)} }, func() {})
	}
	release, ok := open()
	if !ok {
		t.Fatal("reset blocked")
	}
	for _, end := range ends {
		end()
	}
	for i := 2; i < 6; i++ {
		expect(i, "{}", 2*time.Second)
	}
	close(resume)
	expect(0, payload("rotated", "192.0.2.2"), 2*time.Second)
	release()
	if _, ok := open(); !ok {
		t.Fatal("late counts blocked new generation")
	}
	expect(1, "{}", 5*time.Second)
	if sites[1].apiClient.AliveVersion() != 2 {
		t.Fatal("timeout caused downgrade")
	}
}
