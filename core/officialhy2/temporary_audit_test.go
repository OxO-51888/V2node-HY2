package officialhy2

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apernet/hysteria/core/v2/server"
	"github.com/gofrs/flock"
)

func auditTestConfig(t *testing.T) temporaryAuditConfig {
	t.Helper()
	return temporaryAuditConfig{ID: "test-session", StartsAt: time.Now().Add(-time.Second),
		EndsAt: time.Now().Add(time.Hour), OutputDir: filepath.Join(t.TempDir(), "private"), MaxBytes: 1 << 20,
		Scopes: []temporaryAuditScope{{Tag: "biz-B", UserIDs: []int{1, 2}}}}
}

func readAuditTestRecords(t *testing.T, cfg temporaryAuditConfig) []temporaryAuditRecord {
	t.Helper()
	f, err := os.Open(filepath.Join(cfg.OutputDir, cfg.ID+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []temporaryAuditRecord
	s := bufio.NewScanner(f)
	for s.Scan() {
		var r temporaryAuditRecord
		if err := json.Unmarshal(s.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func readAuditTestStatus(t *testing.T, cfg temporaryAuditConfig) temporaryAuditStatus {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(cfg.OutputDir, cfg.ID+".status.json"))
	if err != nil {
		t.Fatal(err)
	}
	var status temporaryAuditStatus
	if err := json.Unmarshal(b, &status); err != nil {
		t.Fatal(err)
	}
	return status
}

type auditTestOutbound struct {
	conn net.Conn
	err  error
}

func (o *auditTestOutbound) TCP(*server.RequestInfo, string) (net.Conn, error) { return o.conn, o.err }
func (o *auditTestOutbound) UDP(*server.RequestInfo, string) (server.UDPConn, error) {
	return nil, o.err
}
func (o *auditTestOutbound) CheckUDP(*server.RequestInfo, string) error { return o.err }

func TestTemporaryAuditDefaultsAndValidation(t *testing.T) {
	t.Setenv(temporaryAuditEnv, "")
	if a, err := temporaryAuditFromEnv(); a != nil || err != nil {
		t.Fatal("default must be disabled", err)
	}
	tests := []struct {
		name string
		edit func(*temporaryAuditConfig)
	}{
		{"no_id", func(c *temporaryAuditConfig) { c.ID = "" }},
		{"path_id", func(c *temporaryAuditConfig) { c.ID = "../secret" }},
		{"missing_end", func(c *temporaryAuditConfig) { c.EndsAt = time.Time{} }},
		{"too_long", func(c *temporaryAuditConfig) { c.EndsAt = c.StartsAt.Add(25 * time.Hour) }},
		{"no_users", func(c *temporaryAuditConfig) { c.Scopes[0].UserIDs = nil }},
		{"invalid_uid", func(c *temporaryAuditConfig) { c.Scopes[0].UserIDs = []int{0} }},
		{"too_many_users", func(c *temporaryAuditConfig) { c.Scopes[0].UserIDs = make([]int, 11) }},
		{"no_scope", func(c *temporaryAuditConfig) { c.Scopes = nil }},
		{"relative_output", func(c *temporaryAuditConfig) { c.OutputDir = "relative" }},
		{"no_cap", func(c *temporaryAuditConfig) { c.MaxBytes = 0 }},
		{"duplicate_scope", func(c *temporaryAuditConfig) { c.Scopes = append(c.Scopes, c.Scopes[0]) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := auditTestConfig(t)
			tt.edit(&cfg)
			if a, err := newTemporaryAudit(cfg, time.Now()); a != nil || err == nil {
				if a != nil {
					a.close()
				}
				t.Fatal("invalid policy accepted")
			}
		})
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"unknown":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(temporaryAuditEnv, path)
	if a, err := temporaryAuditFromEnv(); a != nil || err == nil {
		t.Fatal("unknown field accepted")
	}
	manager, err := New(nil)
	if err != nil {
		t.Fatal("bad audit config prevented proxy manager startup", err)
	}
	defer manager.Close()
	if manager.audit != nil {
		t.Fatal("bad config activated audit")
	}
}

func TestTemporaryAuditIsolationAndRedaction(t *testing.T) {
	cfg := auditTestConfig(t)
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	auth := &Authenticator{users: map[string]int{"secret-uuid-one": 1, "secret-uuid-two": 2, "private-other": 999}}
	original := &auditTestOutbound{err: errors.New("secret-token URL and body must not enter audit")}
	for _, tag := range []string{"gm-B", "nnm-B", "ovo-B", "clash-B", "pianyi-B", "biz-A", "biz-hongkong"} {
		if a.wrap(tag, auth, original) != original {
			t.Fatalf("non-target wrapped: %s", tag)
		}
	}
	o := a.wrap("biz-B", auth, original)
	for _, uuid := range []string{"secret-uuid-one", "secret-uuid-two", "private-other", "unknown"} {
		info := &server.RequestInfo{AuthID: uuid}
		_, err := o.TCP(info, "Example.COM:443")
		if err != original.err {
			t.Fatal("outbound error changed")
		}
		_, _ = o.UDP(info, "[2001:db8::1]:443")
		_ = o.CheckUDP(info, "another.example:8443")
	}
	_, _ = o.TCP(nil, "example.com:443")
	_, _ = o.TCP(&server.RequestInfo{AuthID: "secret-uuid-one"}, "user:password@example.com:443")
	_, _ = o.TCP(&server.RequestInfo{AuthID: "secret-uuid-one"}, "example.com/path?token=secret:443")
	a.close()
	rows := readAuditTestRecords(t, cfg)
	if len(rows) != 6 {
		t.Fatalf("got %d, want 6", len(rows))
	}
	for _, r := range rows {
		if r.Node != "biz-B" || (r.UserID != 1 && r.UserID != 2) || r.Outcome != "error" {
			t.Fatalf("scope leak: %+v", r)
		}
	}
	b, _ := os.ReadFile(filepath.Join(cfg.OutputDir, cfg.ID+".jsonl"))
	for _, secret := range []string{"secret", "private-other", "password", "ClientAddr"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("sensitive value logged: %s", secret)
		}
	}
	status := readAuditTestStatus(t, cfg)
	if status.Written != 6 || status.Invalid != 2 || status.Dropped != 0 {
		t.Fatalf("bad status: %+v", status)
	}
	for _, name := range []string{cfg.ID + ".jsonl", cfg.ID + ".status.json"} {
		st, err := os.Stat(filepath.Join(cfg.OutputDir, name))
		if err != nil || st.Mode().Perm()&0077 != 0 {
			t.Fatal("non-private audit file", err)
		}
	}
}

func TestTemporaryAuditExpiryRestartAndIdentity(t *testing.T) {
	cfg := auditTestConfig(t)
	cfg.EndsAt = time.Now().Add(100 * time.Millisecond)
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	auth := &Authenticator{users: map[string]int{"uuid": 1}}
	o := a.wrap("biz-B", auth, &auditTestOutbound{})
	_, _ = o.TCP(&server.RequestInfo{AuthID: "uuid"}, "before.example:443")
	select {
	case <-a.done:
	case <-time.After(3 * time.Second):
		t.Fatal("audit failed to auto-stop")
	}
	_, _ = o.TCP(&server.RequestInfo{AuthID: "uuid"}, "after.example:443")
	if rows := readAuditTestRecords(t, cfg); len(rows) != 1 || rows[0].Host != "before.example" {
		t.Fatalf("expiry failed: %+v", rows)
	}
	if st := readAuditTestStatus(t, cfg); st.State != "expired" {
		t.Fatalf("wrong expiry status: %+v", st)
	}
	if reopened, err := newTemporaryAudit(cfg, time.Now()); err != nil || reopened != nil {
		t.Fatal("restart renewed expired audit")
	}

	cfg = auditTestConfig(t)
	a, err = newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	if other, err := newTemporaryAudit(cfg, time.Now()); err == nil || other != nil {
		t.Fatal("second writer allowed")
	}
	o = a.wrap("biz-B", auth, &auditTestOutbound{})
	auth.mu.Lock()
	delete(auth.users, "uuid")
	auth.users["rotated-uuid"] = 1
	auth.mu.Unlock()
	_, _ = o.TCP(&server.RequestInfo{AuthID: "uuid"}, "revoked.example:443")
	_, _ = o.TCP(&server.RequestInfo{AuthID: "rotated-uuid"}, "current.example:443")
	a.close()
	if rows := readAuditTestRecords(t, cfg); len(rows) != 1 || rows[0].Host != "current.example" {
		t.Fatalf("identity mapping failed: %+v", rows)
	}
}

func TestTemporaryAuditQueueNeverBlocksAndConcurrentStop(t *testing.T) {
	now := time.Now()
	a := &temporaryAudit{cfg: temporaryAuditConfig{StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}, start: now.Add(-time.Hour), deadline: now.Add(time.Hour), queue: make(chan temporaryAuditRecord, 1)}
	start := time.Now()
	for i := 0; i < 100000; i++ {
		a.enqueue(temporaryAuditRecord{Time: now, UserID: 1})
	}
	if time.Since(start) > 5*time.Second || len(a.queue) != 1 || a.dropped.Load() != 99999 {
		t.Fatal("queue blocked or silently lost metadata")
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				a.enqueue(temporaryAuditRecord{Time: now})
			}
		}()
	}
	a.stop("test")
	wg.Wait()
}

func TestTemporaryAuditStorageBound(t *testing.T) {
	cfg := auditTestConfig(t)
	cfg.MaxBytes = 4096
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	o := a.wrap("biz-B", &Authenticator{users: map[string]int{"uuid": 1}}, &auditTestOutbound{})
	for i := 0; i < 1000; i++ {
		_, _ = o.TCP(&server.RequestInfo{AuthID: "uuid"}, "example.com:443")
	}
	select {
	case <-a.done:
	case <-time.After(3 * time.Second):
		t.Fatal("storage limit did not stop audit")
	}
	st, err := os.Stat(filepath.Join(cfg.OutputDir, cfg.ID+".jsonl"))
	if err != nil || st.Size() > cfg.MaxBytes {
		t.Fatal("storage limit exceeded", err)
	}
	status := readAuditTestStatus(t, cfg)
	if status.State != "storage_limit" || status.Dropped == 0 {
		t.Fatalf("incomplete audit was not reported: %+v", status)
	}
}

func TestTemporaryAuditTargets(t *testing.T) {
	for _, addr := range []string{"example.com:443", "192.0.2.1:80", "[2001:db8::1]:443", "xn--test.example:53"} {
		if _, _, ok := temporaryAuditTarget(addr); !ok {
			t.Fatalf("valid target rejected: %s", addr)
		}
	}
	for _, addr := range []string{"example.com", "example.com:0", "example.com:65536", "example.com/x:443", "user@host:443", "host?token=secret:443", "bad\nhost:443"} {
		if _, _, ok := temporaryAuditTarget(addr); ok {
			t.Fatalf("invalid target accepted: %s", addr)
		}
	}
}

func TestTemporaryAuditDiskFailureIsVisible(t *testing.T) {
	cfg := auditTestConfig(t)
	if err := os.MkdirAll(cfg.OutputDir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(cfg.OutputDir, "closed-disk-")
	if err != nil {
		t.Fatal(err)
	}
	lock := flock.New(filepath.Join(cfg.OutputDir, "test.lock"))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		t.Fatal("lock", err)
	}
	_ = f.Close()
	now := time.Now()
	a := &temporaryAudit{cfg: cfg, start: now.Add(-time.Hour), deadline: now.Add(time.Hour), queue: make(chan temporaryAuditRecord, 1), done: make(chan struct{})}
	a.enqueue(temporaryAuditRecord{Time: now, UserID: 1, Host: "example.com", Port: 443})
	a.stop("stopped")
	go a.writeLoop(f, lock, 0)
	select {
	case <-a.done:
	case <-time.After(3 * time.Second):
		t.Fatal("failed disk blocked shutdown")
	}
	status := readAuditTestStatus(t, cfg)
	if !status.WriteError || !status.SyncError || !status.Incomplete {
		t.Fatalf("disk loss hidden: %+v", status)
	}
}

func TestTemporaryAuditScheduledWindowAndNilOutbound(t *testing.T) {
	cfg := auditTestConfig(t)
	cfg.StartsAt = time.Now().Add(250 * time.Millisecond)
	cfg.EndsAt = cfg.StartsAt.Add(time.Second)
	a, err := newTemporaryAudit(cfg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	o := a.wrap("biz-B", &Authenticator{users: map[string]int{"uuid": 1}}, nil).(*temporaryAuditOutbound)
	if o.Outbound == nil {
		t.Fatal("default outbound not preserved")
	}
	o.record(&server.RequestInfo{AuthID: "uuid"}, "early.example:443", "tcp", "dial", nil)
	time.Sleep(time.Until(cfg.StartsAt) + 20*time.Millisecond)
	o.record(&server.RequestInfo{AuthID: "uuid"}, "during.example:443", "tcp", "dial", nil)
	a.close()
	rows := readAuditTestRecords(t, cfg)
	if len(rows) != 1 || rows[0].Host != "during.example" {
		t.Fatalf("scheduled window violated: %+v", rows)
	}
}

func TestTemporaryAuditScopeStress(t *testing.T) {
	if os.Getenv("V2NODE_STRESS") != "1" {
		t.Skip("explicit stress mode required")
	}
	for _, site := range []string{"gm", "nnm", "ovo", "biz", "clash", "pianyi"} {
		for round := 1; round <= 10; round++ {
			now := time.Now()
			a := &temporaryAudit{cfg: temporaryAuditConfig{StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}, start: now.Add(-time.Hour), deadline: now.Add(time.Hour), queue: make(chan temporaryAuditRecord, 8192), scopes: map[string]map[int]struct{}{"biz-B": {1: {}}}}
			original := &auditTestOutbound{}
			o := a.wrap(site+"-B", &Authenticator{users: map[string]int{"test": 1, "other": 2}}, original)
			for i := 0; i < 1000000; i++ {
				_, _ = o.TCP(&server.RequestInfo{AuthID: "test"}, "example.com:443")
			}
			if site == "biz" {
				if uint64(len(a.queue))+a.dropped.Load() != 1000000 {
					t.Fatal("metadata accounting mismatch")
				}
			} else if len(a.queue) != 0 || a.dropped.Load() != 0 || o != original {
				t.Fatal("cross-site capture")
			}
			for len(a.queue) > 0 {
				if r := <-a.queue; r.UserID != 1 || r.Node != "biz-B" {
					t.Fatal("scope leak under load")
				}
			}
			t.Logf("site=%s round=%d attempts=1000000 scope_isolated=true dropped_audit=%d", site, round, a.dropped.Load())
		}
	}
}

func BenchmarkTemporaryAuditExcludedAccount(b *testing.B) {
	now := time.Now()
	a := &temporaryAudit{cfg: temporaryAuditConfig{StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}, start: now.Add(-time.Hour), deadline: now.Add(time.Hour)}
	o := &temporaryAuditOutbound{Outbound: &auditTestOutbound{}, audit: a, tag: "biz-B", auth: &Authenticator{users: map[string]int{"other": 99}}, users: map[int]struct{}{1: {}}}
	info := &server.RequestInfo{AuthID: "other"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = o.TCP(info, "example.com:443")
	}
}
