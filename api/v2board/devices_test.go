package panel

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"testing"
)

func TestDeviceVersionNegotiation(t *testing.T) {
	replies := make(chan string, 1)
	posted := make(chan string, 2)
	c, stop := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != apiPath+"alive" {
			t.Error("wrong endpoint")
		}
		if r.Method == "POST" {
			b, _ := io.ReadAll(r.Body)
			posted <- string(b)
			io.WriteString(w, `{"accepted":true}`)
			return
		}
		response := <-replies
		if response == "unavailable" {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, response)
	})
	defer stop()
	ctx := context.Background()
	if c.ReportNodeOnlineUsers(ctx, nil) == nil {
		t.Fatal("unnegotiated POST")
	}
	get := func(reply string, valid bool, version int) {
		t.Helper()
		replies <- reply
		_, err := c.GetUserAlive(ctx)
		if (err == nil) != valid || c.AliveVersion() != version {
			t.Fatalf("valid=%t version=%d", err == nil, c.AliveVersion())
		}
	}
	get("unavailable", false, 0)
	get(`{"alive_version":2,"alive":{"7":1}}`, true, 2)
	for _, bad := range []string{"unavailable", `{"alive":null}`, `{"alive":{"7":null}}`, `{"alive":{},"alive_version":null}`, `{"alive_version":3,"alive":{}}`, `{"alive_version":"2","alive":{}}`, `{"alive":{"0":1}}`} {
		get(bad, false, 2)
	}
	const uuid = "Ab-Cd-012-3e"
	data := map[int]OnlineDevices{7: {IPs: []string{"192.0.2.1"}, Generation: DeviceGeneration(uuid)}}
	verify := func(snapshot map[int]OnlineDevices, want string) {
		t.Helper()
		if err := c.ReportNodeOnlineUsers(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
		if <-posted != want {
			t.Fatal("unexpected online payload")
		}
	}
	verify(data, fmt.Sprintf(`{"7":{"ips":["192.0.2.1"],"generation":"%x"}}`, sha256.Sum256([]byte(uuid))))
	verify(map[int]OnlineDevices{}, "{}")
	get(`{"alive":{}}`, true, 1)
	verify(data, `{"7":["192.0.2.1"]}`)
	verify(nil, "{}")
}
