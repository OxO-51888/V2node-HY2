package officialhy2

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	hyclient "github.com/apernet/hysteria/core/v2/client"
	"github.com/apernet/hysteria/core/v2/server"
)

type auditRuntimePolicy struct{ server.Outbound }

func (o auditRuntimePolicy) TCP(info *server.RequestInfo, addr string) (net.Conn, error) {
	if addr == "blocked.invalid:443" {
		return nil, errors.New("blocked")
	}
	return o.Outbound.TCP(info, addr)
}
func (o auditRuntimePolicy) CheckUDP(info *server.RequestInfo, addr string) error {
	if addr == "blocked.invalid:443" {
		return errors.New("blocked")
	}
	return o.Outbound.CheckUDP(info, addr)
}

func TestTemporaryAuditHY2Runtime(t *testing.T) {
	runTemporaryAuditHY2Runtime(t, false)
}

func TestTemporaryAuditCaptureHY2Runtime(t *testing.T) {
	runTemporaryAuditHY2Runtime(t, true)
}

func runTemporaryAuditHY2Runtime(t *testing.T, capture bool) {
	cfg := auditTestConfig(t)
	var captureMu sync.Mutex
	var captured []temporaryAuditRecord
	if capture {
		cfg, _ = remoteAuditTest(t, func(w http.ResponseWriter, r *http.Request) {
			var batch temporaryAuditBatch
			if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
				t.Error(err)
				return
			}
			captureMu.Lock()
			captured = append(captured, batch.Records...)
			captureMu.Unlock()
			remoteAck(w, batch)
		})
		cfg.Capture = true
	}
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	auth := &Authenticator{users: map[string]int{"selected-test": 1, "excluded-test": 999}}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	inner := auditRuntimePolicy{Outbound: server.NewDefaultOutbound()}
	srv, err := server.NewServer(&server.Config{Conn: pc, TLSConfig: server.TLSConfig{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, Authenticator: auth, Outbound: a.wrap("biz-B", auth, inner)})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	defer func() {
		_ = srv.Close()
		select {
		case <-serveDone:
		case <-time.After(3 * time.Second):
			t.Error("server did not stop")
		}
	}()
	origin, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer origin.Close()
	go func() {
		for {
			c, err := origin.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	var udpOrigins []net.PacketConn
	for i := 0; i < 2; i++ {
		p, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		udpOrigins = append(udpOrigins, p)
		go func() {
			b := make([]byte, 2048)
			for {
				n, addr, err := p.ReadFrom(b)
				if err != nil {
					return
				}
				_, _ = p.WriteTo(b[:n], addr)
			}
		}()
	}
	for _, uid := range []string{"selected-test", "excluded-test"} {
		c, _, err := hyclient.NewClient(&hyclient.Config{ServerAddr: pc.LocalAddr(), Auth: uid, TLSConfig: hyclient.TLSConfig{InsecureSkipVerify: true}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		payload := []byte("private-content-cookie-token-must-never-be-logged")
		stream, err := c.TCP(origin.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = stream.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err = stream.Write(payload); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(payload))
		if _, err = io.ReadFull(stream, got); err != nil || !bytes.Equal(got, payload) {
			t.Fatal("TCP changed", err)
		}
		_ = stream.Close()
		blocked, err := c.TCP("blocked.invalid:443")
		if err == nil {
			blocked.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = blocked.Write(payload)
			_, err = blocked.Read(make([]byte, 1))
			blocked.Close()
		}
		if err == nil {
			t.Fatal("audit bypassed block policy")
		}
		u, err := c.UDP()
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range udpOrigins {
			if err = u.Send(payload, p.LocalAddr().String()); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				b, _, e := u.Receive()
				if e == nil && !bytes.Equal(b, payload) {
					e = io.ErrUnexpectedEOF
				}
				done <- e
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				u.Close()
				t.Fatal("UDP runtime timeout")
			}
		}
		u.Close()
		c.Close()
	}
	a.close()
	var rows []temporaryAuditRecord
	if capture {
		captureMu.Lock()
		rows = append(rows, captured...)
		captureMu.Unlock()
	} else {
		rows = readAuditTestRecords(t, cfg)
	}
	if len(rows) < 4 {
		t.Fatalf("missing TCP/UDP target records: %+v", rows)
	}
	wanted := map[string]bool{origin.Addr().String(): false, udpOrigins[0].LocalAddr().String(): false, udpOrigins[1].LocalAddr().String(): false, "blocked.invalid:443": false}
	for _, r := range rows {
		if r.UserID != 1 || r.Node != "biz-B" {
			t.Fatal("excluded account captured")
		}
		for target := range wanted {
			host, port, ok := temporaryAuditTarget(target)
			if ok && r.Host == host && r.Port == port {
				wanted[target] = true
			}
		}
	}
	for addr, seen := range wanted {
		if !seen {
			t.Fatalf("target not recorded: %s", addr)
		}
	}
	var data []byte
	if capture {
		data, err = json.Marshal(rows)
		var tcp, udp bool
		for _, row := range rows {
			if row.Capture != nil {
				tcp = tcp || row.Capture.Kind == "tcp_chunk"
				udp = udp || row.Capture.Kind == "udp_datagram"
			}
		}
		if !tcp || !udp {
			t.Fatal("real TCP/UDP samples missing")
		}
	} else {
		data, err = os.ReadFile(filepath.Join(cfg.OutputDir, cfg.ID+".jsonl"))
	}
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("private-content")) || bytes.Contains(data, []byte("selected-test")) || bytes.Contains(data, []byte("excluded-test")) {
		t.Fatal("payload or credential leaked")
	}
	t.Logf("real HY2 TCP, UDP multi-target, denied TCP, account isolation passed: records=%d", len(rows))
}
