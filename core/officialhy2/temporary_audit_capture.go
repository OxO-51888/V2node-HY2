package officialhy2

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/hysteria/core/v2/server"
	"golang.org/x/net/dns/dnsmessage"
)

const temporaryCaptureSamplesPerDirection = 16
const temporaryCaptureClosed = uint64(1) << 63

// TCP samples are application I/O chunks, not original network packets.
// No bytes from the application payload are retained in a record.
type temporaryAuditCaptureRecord struct {
	FlowID     string `json:"flow_id"`
	Kind       string `json:"kind"`
	Direction  string `json:"direction"`
	Sequence   uint64 `json:"sequence"`
	Bytes      int    `json:"bytes"`
	UpBytes    uint64 `json:"up_bytes"`
	DownBytes  uint64 `json:"down_bytes"`
	UpOps      uint64 `json:"up_ops"`
	DownOps    uint64 `json:"down_ops"`
	DurationMS int64  `json:"duration_ms"`
	DNSName    string `json:"dns_name,omitempty"`
	DNSType    uint16 `json:"dns_type,omitempty"`
}

func temporaryCapturePrefix() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

type temporaryCaptureFlow struct {
	audit       *temporaryAudit
	base        temporaryAuditRecord
	id          string
	start       time.Time
	upBytes     atomic.Uint64
	downBytes   atomic.Uint64
	upOps       atomic.Uint64
	downOps     atomic.Uint64
	closeOnce   sync.Once
	summaryOnce sync.Once
	operations  atomic.Uint64
	closeError  atomic.Bool
}

func (f *temporaryCaptureFlow) begin() bool {
	for {
		state := f.operations.Load()
		if state&temporaryCaptureClosed != 0 {
			return false
		}
		if f.operations.CompareAndSwap(state, state+1) {
			return true
		}
	}
}

func (f *temporaryCaptureFlow) end() {
	if f.operations.Add(^uint64(0)) == temporaryCaptureClosed {
		f.summary()
	}
}

func (o *temporaryAuditOutbound) captureFlow(info *server.RequestInfo, addr, transport string) *temporaryCaptureFlow {
	if !o.audit.cfg.Capture || info == nil || !o.audit.accepts(time.Now()) {
		return nil
	}
	o.auth.mu.RLock()
	id, ok := o.auth.users[info.AuthID]
	o.auth.mu.RUnlock()
	if !ok {
		return nil
	}
	if _, ok := o.users[id]; !ok {
		return nil
	}
	host, port, ok := temporaryAuditTarget(addr)
	if !ok {
		return nil
	}
	return &temporaryCaptureFlow{
		audit: o.audit, start: time.Now(),
		id:   fmt.Sprintf("%s-%d", o.audit.flowPrefix, o.audit.flowSeq.Add(1)),
		base: temporaryAuditRecord{UserID: id, Node: o.tag, Transport: transport, Host: host, Port: port},
	}
}

func (f *temporaryCaptureFlow) observe(direction, addr string, data []byte, n int, err error) {
	if f.audit.stopped.Load() || n < 0 {
		return
	}
	var seq uint64
	if direction == "up" {
		f.upBytes.Add(uint64(n))
		seq = f.upOps.Add(1)
	} else {
		f.downBytes.Add(uint64(n))
		seq = f.downOps.Add(1)
	}
	if seq > temporaryCaptureSamplesPerDirection || (n == 0 && err == nil) {
		return
	}
	now := time.Now()
	if !f.audit.accepts(now) {
		return
	}
	r := f.base
	if addr != "" {
		host, port, ok := temporaryAuditTarget(addr)
		if !ok {
			f.audit.invalid.Add(1)
			return
		}
		r.Host, r.Port = host, port
	}
	kind := "tcp_chunk"
	if r.Transport == "udp" {
		kind = "udp_datagram"
	}
	r.Time, r.Phase, r.Outcome = now.UTC(), "data_sample", "observed"
	if err != nil {
		r.Outcome = "error"
	}
	details := &temporaryAuditCaptureRecord{
		FlowID: f.id, Kind: kind, Direction: direction, Sequence: seq, Bytes: n,
		UpBytes: f.upBytes.Load(), DownBytes: f.downBytes.Load(),
		UpOps: f.upOps.Load(), DownOps: f.downOps.Load(), DurationMS: now.Sub(f.start).Milliseconds(),
	}
	if r.Transport == "udp" && direction == "up" && r.Port == 53 && n == len(data) {
		details.DNSName, details.DNSType = temporaryCaptureDNS(data)
	}
	r.Capture = details
	f.audit.enqueue(r)
}

func temporaryCaptureDNS(data []byte) (string, uint16) {
	if len(data) > 4096 {
		return "", 0
	}
	var p dnsmessage.Parser
	h, err := p.Start(data)
	if err != nil || h.Response {
		return "", 0
	}
	q, err := p.Question()
	if err != nil || q.Class != dnsmessage.ClassINET || q.Type == 0 {
		return "", 0
	}
	name := strings.TrimSuffix(q.Name.String(), ".")
	host, _, ok := temporaryAuditTarget(net.JoinHostPort(name, "53"))
	if !ok || host == "" || strings.Contains(host, ":") {
		return "", 0
	}
	return host, uint16(q.Type)
}

func (f *temporaryCaptureFlow) close(err error) {
	f.closeOnce.Do(func() {
		f.closeError.Store(err != nil)
		// Close must not wait for a blocked Read. The last in-flight operation
		// emits the summary once the underlying connection has been closed.
		if f.operations.Or(temporaryCaptureClosed) == 0 {
			f.summary()
		}
	})
}

func (f *temporaryCaptureFlow) summary() {
	f.summaryOnce.Do(func() {
		now := time.Now()
		if !f.audit.accepts(now) {
			return
		}
		r := f.base
		r.Time, r.Phase, r.Outcome = now.UTC(), "flow_end", "closed"
		if f.closeError.Load() {
			r.Outcome = "error"
		}
		r.Capture = &temporaryAuditCaptureRecord{FlowID: f.id, Kind: "summary", Direction: "both",
			UpBytes: f.upBytes.Load(), DownBytes: f.downBytes.Load(),
			UpOps: f.upOps.Load(), DownOps: f.downOps.Load(), DurationMS: now.Sub(f.start).Milliseconds()}
		f.audit.enqueue(r)
	})
}

type temporaryCaptureTCP struct {
	net.Conn
	flow *temporaryCaptureFlow
}

func (c *temporaryCaptureTCP) Read(b []byte) (int, error) {
	active := c.flow.begin()
	n, err := c.Conn.Read(b)
	if active {
		c.flow.observe("down", "", b, n, err)
		c.flow.end()
	}
	return n, err
}
func (c *temporaryCaptureTCP) Write(b []byte) (int, error) {
	active := c.flow.begin()
	n, err := c.Conn.Write(b)
	if active {
		c.flow.observe("up", "", b, n, err)
		c.flow.end()
	}
	return n, err
}
func (c *temporaryCaptureTCP) Close() error {
	err := c.Conn.Close()
	c.flow.close(err)
	return err
}

type temporaryCaptureUDP struct {
	server.UDPConn
	flow *temporaryCaptureFlow
}

func (c *temporaryCaptureUDP) ReadFrom(b []byte) (int, string, error) {
	active := c.flow.begin()
	n, addr, err := c.UDPConn.ReadFrom(b)
	if active {
		c.flow.observe("down", addr, b, n, err)
		c.flow.end()
	}
	return n, addr, err
}
func (c *temporaryCaptureUDP) WriteTo(b []byte, addr string) (int, error) {
	active := c.flow.begin()
	n, err := c.UDPConn.WriteTo(b, addr)
	if active {
		c.flow.observe("up", addr, b, n, err)
		c.flow.end()
	}
	return n, err
}
func (c *temporaryCaptureUDP) Close() error {
	err := c.UDPConn.Close()
	c.flow.close(err)
	return err
}
