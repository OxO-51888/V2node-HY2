package limiter

import (
	"net"
	"net/netip"
	"sort"

	panel "github.com/OxO-51888/V2node-HY2/api/v2board"
	"github.com/OxO-51888/V2node-HY2/common/format"
)

// A handle belongs to exactly one authenticated QUIC connection. The endpoint
// can change, so neither the port nor the initial IP is a connection ID.
type deviceConn struct {
	ip     netip.Addr
	remote func() net.Addr
	close  func()
}

type deviceSet struct {
	uid        int
	generation string
	refs       map[netip.Addr]int
	conns      map[*deviceConn]struct{}
}

func (d *deviceSet) count(ip netip.Addr) int {
	if d == nil {
		return 0
	}
	return d.refs[ip]
}

func (d *deviceSet) distinct() int {
	if d == nil {
		return 0
	}
	return len(d.refs)
}

func (d *deviceSet) drop(ip netip.Addr) bool {
	d.refs[ip]--
	if d.refs[ip] > 0 {
		return false
	}
	delete(d.refs, ip)
	return true
}

func (d *deviceSet) closeAll() {
	// The set has been detached under stateMu; callbacks can no longer mutate it.
	for c := range d.conns {
		c.close()
	}
}

func sourceIP(addr net.Addr) netip.Addr {
	switch a := addr.(type) {
	case *net.UDPAddr:
		return a.AddrPort().Addr().Unmap().WithZone("")
	case *net.TCPAddr:
		return a.AddrPort().Addr().Unmap().WithZone("")
	}
	return netip.Addr{}
}

func (l *Limiter) DeviceChanges() <-chan struct{} { return l.changed }

func (l *Limiter) RetryDevices() { l.notify() }

func (l *Limiter) notify() {
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

func (l *Limiter) OpenDevice(tag, uuid string, uid int, remote func() net.Addr, kick func()) (func(), bool) {
	ip := sourceIP(remote())
	if !ip.IsValid() {
		return nil, false
	}
	key := format.UserTag(tag, uuid)
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	if uid <= 0 || l.UUIDtoUID[uuid] != uid {
		return nil, false
	}
	if _, reject := l.checkLimitLocked(key, ip); reject {
		return nil, false
	}
	d := l.devices[key]
	if d == nil {
		d = &deviceSet{
			uid: uid, generation: panel.DeviceGeneration(uuid),
			refs: make(map[netip.Addr]int), conns: make(map[*deviceConn]struct{}),
		}
		l.devices[key] = d
	}
	conn := &deviceConn{ip: ip, remote: remote, close: kick}
	d.conns[conn] = struct{}{}
	d.refs[ip]++
	if d.refs[ip] == 1 {
		l.notify()
	}
	return func() {
		l.stateMu.Lock()
		defer l.stateMu.Unlock()
		if l.devices[key] != d {
			return
		}
		if _, exists := d.conns[conn]; !exists {
			return
		}
		delete(d.conns, conn)
		if d.drop(conn.ip) {
			l.notify()
		}
		if len(d.conns) == 0 {
			delete(l.devices, key)
		}
	}, true
}

func (l *Limiter) revokeLocked(key string) *deviceSet {
	if value, ok := l.UserLimitInfo.Load(key); ok {
		u := value.(*UserLimitInfo)
		// Fence both phases: a heartbeat can start between the core's
		// revocation and UpdateUser installing the replacement credentials.
		u.Revoked.Store(true)
		l.deviceEpoch++
		delete(l.remoteDevices, u.UID)
		l.notify()
	}
	d := l.devices[key]
	delete(l.devices, key)
	return d
}

func (l *Limiter) RevokeUser(key string) {
	l.stateMu.Lock()
	d := l.revokeLocked(key)
	l.stateMu.Unlock()
	if d != nil {
		d.closeAll()
	}
}

type DeviceSnapshot struct {
	Users map[int]panel.OnlineDevices
	epoch uint64
}

func (l *Limiter) Snapshot() DeviceSnapshot {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	s := DeviceSnapshot{Users: make(map[int]panel.OnlineDevices, len(l.devices)), epoch: l.deviceEpoch}
	for _, d := range l.devices {
		// Follow only address changes observed on the very same QUIC connection.
		for conn := range d.conns {
			if ip := sourceIP(conn.remote()); ip.IsValid() && ip != conn.ip {
				d.drop(conn.ip)
				conn.ip = ip
				d.refs[ip]++
			}
		}
		ips := make([]string, 0, len(d.refs))
		for ip := range d.refs {
			ips = append(ips, ip.String())
		}
		sort.Strings(ips)
		s.Users[d.uid] = panel.OnlineDevices{IPs: ips, Generation: d.generation}
	}
	return s
}

// Counts include the snapshot accepted by the panel, not the current set of
// connections. Subtract the former so a local disconnect frees a slot at once.
func (l *Limiter) RefreshDevices(s DeviceSnapshot, counts map[int]int) {
	l.stateMu.Lock()
	defer l.stateMu.Unlock()
	if s.epoch != l.deviceEpoch {
		return
	}
	remote := make(map[int]int)
	for uid, n := range counts {
		if extra := n - len(s.Users[uid].IPs); extra > 0 {
			remote[uid] = extra
		}
	}
	l.remoteDevices = remote
}
