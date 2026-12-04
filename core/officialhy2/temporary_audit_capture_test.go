package officialhy2

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apernet/hysteria/core/v2/server"
	"golang.org/x/net/dns/dnsmessage"
)

func captureFixture() (*temporaryAudit, *temporaryAuditOutbound) {
	now := time.Now()
	a := &temporaryAudit{cfg: temporaryAuditConfig{Capture: true, StartsAt: now.Add(-time.Second), EndsAt: now.Add(time.Hour)},
		start: now.Add(-time.Second), deadline: now.Add(time.Hour), flowPrefix: strings.Repeat("a", 24),
		queue: make(chan temporaryAuditRecord, 8192), scopes: map[string]map[int]struct{}{"biz-B": {1: {}}}}
	o := &temporaryAuditOutbound{audit: a, tag: "biz-B", users: a.scopes["biz-B"], auth: &Authenticator{users: map[string]int{"secret": 1, "excluded": 2}}}
	return a, o
}

func drainCapture(a *temporaryAudit) []temporaryAuditRecord {
	var rows []temporaryAuditRecord
	for len(a.queue) > 0 {
		rows = append(rows, <-a.queue)
	}
	return rows
}

func TestTemporaryAuditCaptureScopeSamplesAndExpiry(t *testing.T) {
	a, o := captureFixture()
	for _, info := range []*server.RequestInfo{nil, {AuthID: "excluded"}, {AuthID: "unknown"}} {
		if o.captureFlow(info, "example.com:443", "tcp") != nil {
			t.Fatal("captured excluded identity")
		}
	}
	original := &auditTestOutbound{}
	for _, tag := range []string{"biz-A", "biz-hongkong", "another-B"} {
		if a.wrap(tag, o.auth, original) != original {
			t.Fatal("captured excluded node")
		}
	}
	f := o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "example.com:443", "tcp")
	for i := 0; i < 40; i++ {
		f.observe("up", "", []byte("SECRET_BODY"), 11, nil)
		f.observe("down", "", []byte("SECRET_BODY"), 11, nil)
	}
	f.close(nil)
	f.close(nil)
	rows := drainCapture(a)
	if len(rows) != 33 {
		t.Fatalf("got %d records, want 32 samples and one summary", len(rows))
	}
	s := rows[len(rows)-1].Capture
	if s.UpBytes != 440 || s.DownBytes != 440 || s.UpOps != 40 || s.DownOps != 40 || s.Kind != "summary" {
		t.Fatalf("bad summary: %+v", s)
	}
	b, _ := json.Marshal(rows)
	if strings.Contains(string(b), "SECRET_BODY") || strings.Contains(string(b), "secret") {
		t.Fatal("payload or credential retained")
	}
	a.deadline = time.Now().Add(-time.Second)
	if o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "example.com:443", "tcp") != nil {
		t.Fatal("flow admitted after expiry")
	}
	f.observe("up", "", nil, 1, nil)
	if len(a.queue) != 0 {
		t.Fatal("record emitted after expiry")
	}
	for i := 0; i < 10000; i++ {
		a.queue <- temporaryAuditRecord{}
		if len(a.queue) == cap(a.queue) {
			break
		}
	}
	a.deadline = time.Now().Add(time.Hour)
	f = o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "example.com:443", "tcp")
	start := time.Now()
	f.observe("up", "", nil, 1, nil)
	if time.Since(start) > time.Second || a.dropped.Load() != 1 {
		t.Fatal("saturated audit queue blocked forwarding")
	}
}

type captureConn struct {
	net.Conn
	n      int
	err    error
	closed chan struct{}
}

func (c *captureConn) Read(b []byte) (int, error) {
	if c.closed != nil {
		<-c.closed
	}
	copy(b, "SECRET")
	return c.n, c.err
}
func (c *captureConn) Write(b []byte) (int, error) { return c.n, c.err }
func (c *captureConn) Close() error {
	if c.closed != nil {
		close(c.closed)
	}
	return nil
}

type captureUDP struct {
	n    int
	err  error
	addr string
}

func (c *captureUDP) ReadFrom(b []byte) (int, string, error) {
	copy(b, "SECRET")
	return c.n, c.addr, c.err
}
func (c *captureUDP) WriteTo(b []byte, addr string) (int, error) { return c.n, c.err }
func (c *captureUDP) Close() error                               { return nil }

func TestTemporaryAuditCapturePreservesIOAndClose(t *testing.T) {
	a, o := captureFixture()
	f := o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "example.com:443", "tcp")
	errExpected := errors.New("private error details")
	c := &temporaryCaptureTCP{Conn: &captureConn{n: 3, err: errExpected}, flow: f}
	if n, err := c.Write([]byte("SECRET")); n != 3 || err != errExpected {
		t.Fatal("partial write changed")
	}
	if n, err := c.Read(make([]byte, 16)); n != 3 || err != errExpected {
		t.Fatal("read changed")
	}
	c.Close()
	rows := drainCapture(a)
	if rows[2].Capture.UpBytes != 3 || rows[2].Capture.DownBytes != 3 {
		t.Fatal("wrong partial byte accounting")
	}
	f = o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "example.com:443", "tcp")
	blocked := &captureConn{n: 6, err: io.EOF, closed: make(chan struct{})}
	c = &temporaryCaptureTCP{Conn: blocked, flow: f}
	done := make(chan struct{})
	go func() { defer close(done); c.Read(make([]byte, 16)) }()
	deadline := time.Now().Add(time.Second)
	for f.operations.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if f.operations.Load() != 1 {
		t.Fatal("read did not start")
	}
	c.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("close blocked in-flight read")
	}
	rows = drainCapture(a)
	if len(rows) != 2 || rows[1].Capture.DownBytes != 6 || rows[1].Capture.Kind != "summary" {
		t.Fatal("summary raced final read")
	}
	if f.begin() {
		t.Fatal("closed flow admitted another audit operation")
	}
	uf := o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "example.com:443", "udp")
	u := &temporaryCaptureUDP{UDPConn: &captureUDP{n: 3, err: errExpected, addr: "[2001:db8::1]:8443"}, flow: uf}
	if n, err := u.WriteTo([]byte("SECRET"), "other.example:53"); n != 3 || err != errExpected {
		t.Fatal("UDP write changed")
	}
	if n, addr, err := u.ReadFrom(make([]byte, 16)); n != 3 || addr != "[2001:db8::1]:8443" || err != errExpected {
		t.Fatal("UDP read changed")
	}
	u.Close()
	rows = drainCapture(a)
	if rows[0].Host != "other.example" || rows[0].Port != 53 || rows[1].Host != "2001:db8::1" {
		t.Fatal("UDP destination mislabeled")
	}
}

func TestTemporaryAuditCaptureDNSAndConcurrentTotals(t *testing.T) {
	query := dnsmessage.Message{Header: dnsmessage.Header{ID: 1}, Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName("example.com."), Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET}}}
	data, err := query.Pack()
	if err != nil {
		t.Fatal(err)
	}
	if name, kind := temporaryCaptureDNS(data); name != "example.com" || kind != 28 {
		t.Fatal("valid DNS question not parsed")
	}
	query.Header.Response = true
	response, _ := query.Pack()
	for _, b := range [][]byte{nil, []byte("SECRET"), make([]byte, 5000), response} {
		if name, kind := temporaryCaptureDNS(b); name != "" || kind != 0 {
			t.Fatal("invalid query accepted")
		}
	}
	a, o := captureFixture()
	f := o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "1.1.1.1:53", "udp")
	f.observe("up", "1.1.1.1:53", data, len(data), nil)
	row := <-a.queue
	if row.Capture.DNSName != "example.com" || row.Capture.DNSType != 28 {
		t.Fatal("DNS metadata missing")
	}
	f = o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "example.com:443", "tcp")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				if f.begin() {
					f.observe("up", "", nil, 10, nil)
					f.end()
				}
			}
		}()
	}
	wg.Wait()
	f.close(nil)
	rows := drainCapture(a)
	if len(rows) != 17 || rows[16].Capture.UpBytes != 80000 || rows[16].Capture.UpOps != 8000 {
		t.Fatal("concurrent accounting mismatch")
	}
}

func TestTemporaryAuditCaptureRemoteOnly(t *testing.T) {
	cfg := auditTestConfig(t)
	cfg.Capture = true
	if a, err := newTemporaryAudit(cfg, time.Now()); a != nil || err == nil {
		t.Fatal("capture allowed node storage")
	}
	var mu sync.Mutex
	var rows []temporaryAuditRecord
	cfg, unused := remoteAuditTest(t, func(w http.ResponseWriter, r *http.Request) {
		var b temporaryAuditBatch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		rows = append(rows, b.Records...)
		mu.Unlock()
		remoteAck(w, b)
	})
	cfg.Capture = true
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	auth := &Authenticator{users: map[string]int{"secret": 1, "excluded": 999}}
	original := &auditTestOutbound{conn: &captureConn{n: 3}}
	o := a.wrap("biz-B", auth, original)
	excluded, _ := o.TCP(&server.RequestInfo{AuthID: "excluded"}, "example.com:443")
	if excluded != original.conn {
		t.Fatal("excluded connection wrapped")
	}
	c, err := o.TCP(&server.RequestInfo{AuthID: "secret"}, "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	c.Write([]byte("SECRET"))
	c.Close()
	a.close()
	mu.Lock()
	defer mu.Unlock()
	if len(rows) != 3 || rows[1].Phase != "data_sample" || rows[2].Phase != "flow_end" {
		t.Fatal("remote capture missing")
	}
	entries, err := os.ReadDir(filepath.Dir(unused))
	if err != nil || len(entries) != 0 {
		t.Fatal("capture created local files")
	}
}

func BenchmarkTemporaryAuditCaptureSteadyState(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		name := "plain"
		if enabled {
			name = "selected_capture"
		}
		b.Run(name, func(b *testing.B) {
			var c net.Conn = &captureConn{n: 32768}
			if enabled {
				_, o := captureFixture()
				f := o.captureFlow(&server.RequestInfo{AuthID: "secret"}, "example.com:443", "tcp")
				c = &temporaryCaptureTCP{Conn: c, flow: f}
			}
			data := make([]byte, 32768)
			b.SetBytes(int64(len(data)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.Write(data)
			}
		})
	}
}
