package officialhy2

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func remoteAuditTest(t *testing.T, handler http.HandlerFunc) (temporaryAuditConfig, string) {
	t.Helper()
	s := httptest.NewTLSServer(handler)
	t.Cleanup(s.Close)
	cfg := auditTestConfig(t)
	unused := cfg.OutputDir
	cfg.OutputDir = ""
	cfg.Remote = &temporaryAuditRemoteConfig{URL: s.URL + "/v1/audit", Token: strings.Repeat("a", 64),
		CA: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))}
	return cfg, unused
}

func auditRemoteRecord() temporaryAuditRecord {
	return temporaryAuditRecord{Time: time.Now().UTC(), UserID: 1, Node: "biz-B", Transport: "tcp",
		Host: "example.com", Port: 443, Phase: "dial", Outcome: "connected"}
}

func remoteAck(w http.ResponseWriter, b temporaryAuditBatch) {
	_ = json.NewEncoder(w).Encode(map[string]any{"batch_id": b.BatchID, "accepted": len(b.Records)})
}

func TestTemporaryAuditRemoteNoLocalFilesAndAcknowledgedRetry(t *testing.T) {
	var mu sync.Mutex
	seen := make(map[string]string)
	var records, retries int
	cfg, unused := remoteAuditTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 64) {
			t.Error("authentication missing")
		}
		body, _ := io.ReadAll(r.Body)
		var b temporaryAuditBatch
		if err := json.Unmarshal(body, &b); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if old, ok := seen[b.BatchID]; ok {
			if old != string(body) {
				t.Error("retried batch changed after ambiguous acknowledgement")
			}
			retries++
		} else {
			seen[b.BatchID] = string(body)
			records += len(b.Records)
			if len(b.Records) > 0 {
				w.WriteHeader(503) // Collector committed, but acknowledgement was lost.
				return
			}
		}
		remoteAck(w, b)
	})
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a.enqueue(auditRemoteRecord())
	a.close()
	mu.Lock()
	defer mu.Unlock()
	if records != 1 || retries == 0 {
		t.Fatalf("records=%d retries=%d", records, retries)
	}
	entries, err := os.ReadDir(filepath.Dir(unused))
	if err != nil || len(entries) != 0 {
		t.Fatal("remote mode created local audit files", err, entries)
	}
}

func TestTemporaryAuditRemoteValidation(t *testing.T) {
	cfg, _ := remoteAuditTest(t, func(w http.ResponseWriter, r *http.Request) {})
	for _, edit := range []func(*temporaryAuditConfig){
		func(c *temporaryAuditConfig) { c.OutputDir = t.TempDir() },
		func(c *temporaryAuditConfig) { c.Remote.URL = "http://example.com/v1/audit" },
		func(c *temporaryAuditConfig) { c.Remote.URL += "?token=secret" },
		func(c *temporaryAuditConfig) { c.Remote.URL = "https://user:pass@example.com/v1/audit" },
		func(c *temporaryAuditConfig) { c.Remote.CA = "bad" },
		func(c *temporaryAuditConfig) { c.Remote.Token = strings.Repeat("x", 64) },
	} {
		c := cfg
		remote := *cfg.Remote
		c.Remote = &remote
		edit(&c)
		if a, err := newTemporaryAudit(c, time.Now()); a != nil || err == nil {
			if a != nil {
				a.close()
			}
			t.Fatal("invalid remote configuration accepted")
		}
	}
}

func TestTemporaryAuditRemoteUnavailableBoundedAndExpiry(t *testing.T) {
	var requests atomic.Int64
	cfg, unused := remoteAuditTest(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(503)
	})
	cfg.EndsAt = time.Now().Add(100 * time.Millisecond)
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a.enqueue(auditRemoteRecord())
	select {
	case <-a.done:
	case <-time.After(9 * time.Second):
		t.Fatal("unreachable collector blocked expiry")
	}
	if a.dropped.Load() != 1 || requests.Load() == 0 {
		t.Fatal("unconfirmed record loss not accounted")
	}
	if _, err := os.Stat(unused); !os.IsNotExist(err) {
		t.Fatal("unreachable collector caused local fallback")
	}
	if restored, err := newTemporaryAudit(cfg, time.Now()); restored != nil || err != nil {
		t.Fatal("restart renewed expired remote audit", err)
	}
}

func TestTemporaryAuditRemoteBlockedCollectorDoesNotBlockEnqueue(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	cfg, _ := remoteAuditTest(t, func(w http.ResponseWriter, r *http.Request) {
		var b temporaryAuditBatch
		_ = json.NewDecoder(r.Body).Decode(&b)
		once.Do(func() { close(entered) })
		<-release
		remoteAck(w, b)
	})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 128; i++ {
		a.enqueue(auditRemoteRecord())
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("collector not reached")
	}
	start := time.Now()
	for i := 0; i < 100000; i++ {
		a.enqueue(auditRemoteRecord())
	}
	if time.Since(start) > 2*time.Second || a.dropped.Load() == 0 {
		t.Error("audit queue blocked or was not bounded")
	}
	releaseOnce.Do(func() { close(release) })
	a.close()
}
