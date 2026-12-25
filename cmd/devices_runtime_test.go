//go:build linux

package cmd

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	hyclient "github.com/apernet/hysteria/core/v2/client"
)

type runtimeDevices struct {
	rotate atomic.Bool
	state  [7]atomic.Int32
}

func TestContractRuntimeDevices(t *testing.T) {
	testContractRuntimeProcess(t, false, false, &runtimeDevices{})
}

// Node six is a legacy panel. All clients share the same loopback IP.
func (d *runtimeDevices) alive(t *testing.T, id int, w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		version := `,"alive_version":2`
		if id == 6 {
			version = ""
		}
		count := ""
		if d.state[id].Load() != 0 {
			count = fmt.Sprintf(`"%d":1`, id)
		}
		fmt.Fprintf(w, `{"alive":{%s}%s}`, count, version)
		return
	}
	want := func(uuid string) string {
		if id == 6 {
			return `{"6":["127.0.0.1"]}`
		}
		return fmt.Sprintf(`{"%d":{"ips":["127.0.0.1"],"generation":"%x"}}`, id, sha256.Sum256([]byte(uuid)))
	}
	body, _ := io.ReadAll(r.Body)
	switch {
	case string(body) == "{}":
		d.state[id].Store(0)
	case string(body) == want(fmt.Sprintf("user-%d", id)):
		d.state[id].Store(1)
	case id == 1 && d.rotate.Load() && string(body) == want("Rotated-01"):
		d.state[id].Store(2)
	default:
		t.Errorf("node %d: unexpected online identity, format or IP", id)
		w.WriteHeader(422)
		return
	}
	io.WriteString(w, `{"accepted":true}`)
}

func (d *runtimeDevices) exercise(t *testing.T, connect func(int) hyclient.Client, echo func(hyclient.Client) error) {
	wait := func(id int, want int32, limit time.Duration) {
		t.Helper()
		until := time.Now().Add(limit)
		for d.state[id].Load() != want {
			if time.Now().After(until) {
				t.Fatalf("node %d: expected state %d, got %d", id, want, d.state[id].Load())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	var clients [7]hyclient.Client
	for id := 1; id <= 6; id++ {
		c := connect(id)
		clients[id] = c
		defer c.Close()
	}
	for id := 1; id <= 4; id++ {
		wait(id, 1, 2*time.Second)
	}
	// Both a v2 and a legacy panel must see ordinary connections by the
	// first scheduled heartbeat, even without any application traffic.
	wait(5, 1, 6*time.Second)
	wait(6, 1, 2*time.Second)
	dup := connect(1)
	clients[1].Close()
	if err := echo(dup); err != nil {
		t.Fatal("duplicate closed its peer")
	}
	start := time.Now()
	clients[6].Close()
	wait(6, 0, 2*time.Second)
	t.Logf("last disconnect to empty snapshot: %s", time.Since(start))
	wait(1, 1, time.Second)
	d.rotate.Store(true)
	wait(1, 0, 12*time.Second)
	if err := echo(dup); err == nil {
		t.Fatal("rotated subscription still forwarded")
	}
	dup.Close()
	fresh := connect(1)
	defer fresh.Close()
	wait(1, 2, 2*time.Second)
	if err := echo(fresh); err != nil {
		t.Fatal("new subscription failed")
	}
	for id := 2; id <= 5; id++ {
		if d.state[id].Load() != 1 || echo(clients[id]) != nil {
			t.Fatalf("idle node %d disconnected or missing", id)
		}
	}
	t.Log("mixed panels, same IP, rotation, new generation and unaffected idle sessions passed")
}
