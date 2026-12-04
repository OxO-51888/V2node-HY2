package officialhy2

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/hysteria/core/v2/server"
	"github.com/gofrs/flock"
	log "github.com/sirupsen/logrus"
)

const temporaryAuditEnv = "V2NODE_TEMP_AUDIT_CONFIG"
const temporaryAuditQueueSize = 8192
const temporaryAuditMaxBytes = 256 << 20

type temporaryAuditScope struct {
	Tag     string `json:"tag"`
	UserIDs []int  `json:"user_ids"`
}

type temporaryAuditConfig struct {
	ID        string                      `json:"id"`
	StartsAt  time.Time                   `json:"starts_at"`
	EndsAt    time.Time                   `json:"ends_at"`
	OutputDir string                      `json:"output_dir"`
	MaxBytes  int64                       `json:"max_bytes"`
	Scopes    []temporaryAuditScope       `json:"scopes"`
	Remote    *temporaryAuditRemoteConfig `json:"remote,omitempty"`
	Capture   bool                        `json:"capture,omitempty"`
}

// Records describe connection attempts, not page views or decrypted content.
type temporaryAuditRecord struct {
	Time      time.Time                    `json:"time"`
	UserID    int                          `json:"user_id"`
	Node      string                       `json:"node"`
	Transport string                       `json:"transport"`
	Host      string                       `json:"host"`
	Port      uint16                       `json:"port"`
	Phase     string                       `json:"phase"`
	Outcome   string                       `json:"outcome"`
	Capture   *temporaryAuditCaptureRecord `json:"capture,omitempty"`
}

type temporaryAuditStatus struct {
	ID         string    `json:"id"`
	StartsAt   time.Time `json:"starts_at"`
	EndsAt     time.Time `json:"ends_at"`
	Updated    time.Time `json:"updated_at"`
	State      string    `json:"state"`
	Written    uint64    `json:"written"`
	Dropped    uint64    `json:"dropped"`
	Invalid    uint64    `json:"invalid_target"`
	Bytes      int64     `json:"bytes"`
	WriteError bool      `json:"write_error"`
	SyncError  bool      `json:"sync_error"`
	Incomplete bool      `json:"incomplete"`
}

type temporaryAudit struct {
	cfg        temporaryAuditConfig
	scopes     map[string]map[int]struct{}
	deadline   time.Time
	start      time.Time
	queue      chan temporaryAuditRecord
	done       chan struct{}
	mu         sync.RWMutex
	stopped    atomic.Bool
	reason     string
	dropped    atomic.Uint64
	invalid    atomic.Uint64
	flowSeq    atomic.Uint64
	flowPrefix string
}

var temporaryAuditID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func temporaryAuditFromEnv() (*temporaryAudit, error) {
	name := os.Getenv(temporaryAuditEnv)
	if name == "" {
		return nil, nil
	}
	if !filepath.IsAbs(name) {
		return nil, errors.New("temporary audit config path must be absolute")
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() > 32768 || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("temporary audit config must be a private regular file below 32 KiB")
	}
	dec := json.NewDecoder(io.LimitReader(f, 32769))
	dec.DisallowUnknownFields()
	var cfg temporaryAuditConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, errors.New("invalid temporary audit config")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, errors.New("trailing temporary audit config data")
	}
	return newTemporaryAudit(cfg, time.Now())
}

func newTemporaryAudit(cfg temporaryAuditConfig, now time.Time) (*temporaryAudit, error) {
	if !temporaryAuditID.MatchString(cfg.ID) || cfg.StartsAt.IsZero() || cfg.EndsAt.IsZero() ||
		!cfg.EndsAt.After(cfg.StartsAt) || cfg.EndsAt.Sub(cfg.StartsAt) > 24*time.Hour {
		return nil, errors.New("temporary audit requires an ID and an absolute window no longer than 24 hours")
	}
	if !now.Before(cfg.EndsAt) {
		return nil, nil // A restart never renews an expired audit.
	}
	if cfg.StartsAt.Sub(now) > 30*time.Minute || (cfg.Remote == nil && !filepath.IsAbs(cfg.OutputDir)) ||
		cfg.MaxBytes < 4096 || cfg.MaxBytes > temporaryAuditMaxBytes || len(cfg.Scopes) == 0 || len(cfg.Scopes) > 4 {
		return nil, errors.New("invalid temporary audit limits")
	}
	a := &temporaryAudit{
		cfg: cfg, scopes: make(map[string]map[int]struct{}),
		deadline: now.Add(cfg.EndsAt.Sub(now)), start: now.Add(cfg.StartsAt.Sub(now)),
		queue: make(chan temporaryAuditRecord, temporaryAuditQueueSize), done: make(chan struct{}),
	}
	for _, scope := range cfg.Scopes {
		if len(scope.Tag) == 0 || len(scope.Tag) > 512 || strings.ContainsAny(scope.Tag, "\r\n\x00") ||
			len(scope.UserIDs) == 0 || len(scope.UserIDs) > 10 || a.scopes[scope.Tag] != nil {
			return nil, errors.New("invalid temporary audit scope")
		}
		ids := make(map[int]struct{}, len(scope.UserIDs))
		for _, id := range scope.UserIDs {
			if id <= 0 {
				return nil, errors.New("invalid temporary audit user ID")
			}
			ids[id] = struct{}{}
		}
		a.scopes[scope.Tag] = ids
	}
	if cfg.Capture {
		if cfg.Remote == nil {
			return nil, errors.New("temporary capture requires remote-only storage")
		}
		var err error
		a.flowPrefix, err = temporaryCapturePrefix()
		if err != nil {
			return nil, errors.New("temporary capture initialization failed")
		}
	}
	if cfg.Remote != nil {
		if cfg.OutputDir != "" {
			return nil, errors.New("remote audit must not have a local output directory")
		}
		client, err := cfg.Remote.client()
		if err != nil {
			return nil, err
		}
		go a.remoteLoop(client)
		return a, nil
	}
	if err := os.MkdirAll(cfg.OutputDir, 0700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(cfg.OutputDir)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("temporary audit output directory must be private and not a symlink")
	}
	name := filepath.Join(cfg.OutputDir, cfg.ID+".jsonl")
	lock := flock.New(name+".lock", flock.SetFlag(os.O_CREATE|os.O_RDWR), flock.SetPermissions(0600))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		return nil, errors.New("temporary audit output is locked")
	}
	f, err := openTemporaryAuditLog(name)
	if err != nil {
		_ = lock.Unlock()
		return nil, err
	}
	st, err = f.Stat()
	if err != nil || st.Size() >= cfg.MaxBytes {
		_ = f.Close()
		_ = lock.Unlock()
		return nil, errors.New("temporary audit storage limit reached")
	}
	go a.writeLoop(f, lock, st.Size())
	return a, nil
}

func openTemporaryAuditLog(name string) (*os.File, error) {
	st, err := os.Lstat(name)
	if err == nil && (!st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0) {
		return nil, errors.New("temporary audit log must be a private regular file")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() || actual.Mode().Perm()&0077 != 0 || (st != nil && !os.SameFile(st, actual)) {
		_ = f.Close()
		return nil, errors.New("temporary audit log changed while opening")
	}
	return f, nil
}

func (a *temporaryAudit) stop(reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped.CompareAndSwap(false, true) {
		a.reason = reason
		close(a.queue)
	}
}

func (a *temporaryAudit) close() {
	a.stop("stopped")
	<-a.done
}

func (a *temporaryAudit) accepts(now time.Time) bool {
	return !a.stopped.Load() && !now.Before(a.start) && now.Before(a.deadline) &&
		!now.Before(a.cfg.StartsAt) && now.Before(a.cfg.EndsAt)
}

func (a *temporaryAudit) enqueue(r temporaryAuditRecord) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.accepts(time.Now()) {
		return
	}
	select {
	case a.queue <- r:
	default:
		a.dropped.Add(1) // Drop audit metadata, never stall or drop proxy traffic.
	}
}

func (a *temporaryAudit) writeLoop(f *os.File, lock *flock.Flock, size int64) {
	defer close(a.done)
	defer lock.Unlock()
	defer f.Close()
	buffer := bufio.NewWriterSize(f, 65536)
	timer := time.NewTimer(time.Until(a.deadline))
	defer timer.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	status := temporaryAuditStatus{ID: a.cfg.ID, StartsAt: a.cfg.StartsAt, EndsAt: a.cfg.EndsAt, State: "active", Bytes: size}
	failed := false
	flush := func() {
		if err := buffer.Flush(); err != nil {
			failed = true
			status.WriteError = true
			a.stop("write_error")
		}
	}
	writeStatus := func() {
		status.Updated = time.Now().UTC()
		status.Dropped, status.Invalid = a.dropped.Load(), a.invalid.Load()
		status.Incomplete = status.Dropped > 0 || status.WriteError || status.SyncError
		if a.stopped.Load() {
			a.mu.RLock()
			status.State = a.reason
			a.mu.RUnlock()
		} else if time.Now().Before(a.start) {
			status.State = "scheduled"
		} else {
			status.State = "active"
		}
		if err := a.writeStatus(status); err != nil {
			a.stop("status_error")
			log.Warn("Temporary audit status write failed; audit stopped, proxy unaffected")
		}
	}
	writeStatus()
	for {
		select {
		case r, ok := <-a.queue:
			if !ok {
				flush()
				if err := f.Sync(); err != nil {
					status.SyncError = true
					log.Warn("Temporary audit final sync failed")
				}
				writeStatus()
				return
			}
			if failed {
				a.dropped.Add(1)
				continue
			}
			line, _ := json.Marshal(r)
			line = append(line, '\n')
			if status.Bytes+int64(len(line)) > a.cfg.MaxBytes {
				failed = true
				a.dropped.Add(1)
				a.stop("storage_limit")
				continue
			}
			if _, err := buffer.Write(line); err != nil {
				failed = true
				status.WriteError = true
				a.dropped.Add(1)
				a.stop("write_error")
				continue
			}
			status.Bytes += int64(len(line))
			status.Written++
		case <-tick.C:
			flush()
			writeStatus()
		case <-timer.C:
			a.stop("expired")
		}
	}
}

func (a *temporaryAudit) writeStatus(status temporaryAuditStatus) error {
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(a.cfg.OutputDir, ".audit-status-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(a.cfg.OutputDir, a.cfg.ID+".status.json"))
}

type temporaryAuditOutbound struct {
	server.Outbound
	audit *temporaryAudit
	tag   string
	auth  *Authenticator
	users map[int]struct{}
}

func (a *temporaryAudit) wrap(tag string, auth *Authenticator, outbound server.Outbound) server.Outbound {
	users := a.scopes[tag]
	if len(users) == 0 || auth == nil || a.stopped.Load() {
		return outbound
	}
	if outbound == nil {
		outbound = server.NewDefaultOutbound()
	}
	return &temporaryAuditOutbound{Outbound: outbound, audit: a, tag: tag, auth: auth, users: users}
}

func (o *temporaryAuditOutbound) TCP(info *server.RequestInfo, addr string) (net.Conn, error) {
	c, err := o.Outbound.TCP(info, addr)
	o.record(info, addr, "tcp", "dial", err)
	if c != nil && err == nil {
		if flow := o.captureFlow(info, addr, "tcp"); flow != nil {
			c = &temporaryCaptureTCP{Conn: c, flow: flow}
		}
	}
	return c, err
}

func (o *temporaryAuditOutbound) UDP(info *server.RequestInfo, addr string) (server.UDPConn, error) {
	c, err := o.Outbound.UDP(info, addr)
	o.record(info, addr, "udp", "session", err)
	if c != nil && err == nil {
		if flow := o.captureFlow(info, addr, "udp"); flow != nil {
			c = &temporaryCaptureUDP{UDPConn: c, flow: flow}
		}
	}
	return c, err
}

func (o *temporaryAuditOutbound) CheckUDP(info *server.RequestInfo, addr string) error {
	err := o.Outbound.CheckUDP(info, addr)
	o.record(info, addr, "udp", "target_check", err)
	return err
}

func (o *temporaryAuditOutbound) record(info *server.RequestInfo, addr, transport, phase string, err error) {
	now := time.Now()
	if info == nil || !o.audit.accepts(now) {
		return
	}
	o.auth.mu.RLock()
	id, ok := o.auth.users[info.AuthID]
	o.auth.mu.RUnlock()
	if !ok {
		return
	}
	if _, ok := o.users[id]; !ok {
		return
	}
	host, port, valid := temporaryAuditTarget(addr)
	if !valid {
		o.audit.invalid.Add(1)
		return
	}
	outcome := "allowed"
	if transport == "tcp" {
		outcome = "connected"
	}
	if err != nil {
		outcome = "error" // Error strings can contain credentials or full URLs.
	}
	o.audit.enqueue(temporaryAuditRecord{Time: now.UTC(), UserID: id, Node: o.tag,
		Transport: transport, Host: host, Port: port, Phase: phase, Outcome: outcome})
}

func temporaryAuditTarget(addr string) (string, uint16, bool) {
	host, rawPort, err := net.SplitHostPort(addr)
	if err != nil || len(host) == 0 || len(host) > 253 {
		return "", 0, false
	}
	port, err := strconv.ParseUint(rawPort, 10, 16)
	if err != nil || port == 0 {
		return "", 0, false
	}
	if net.ParseIP(host) == nil {
		for _, c := range host {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
				return "", 0, false
			}
		}
	}
	return strings.ToLower(host), uint16(port), true
}

var _ server.Outbound = (*temporaryAuditOutbound)(nil)
