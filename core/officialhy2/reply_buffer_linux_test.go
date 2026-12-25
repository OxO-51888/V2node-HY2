package officialhy2

import (
	"net"
	"testing"
	"time"
)

func TestReplyBufferRequestBounds(t *testing.T) {
	half := udpReplyBufferTarget / 2
	for _, tc := range [][3]int{
		{212992, 32 << 20, half},
		{212992, 120000, 120000},
		{212992, 65536, 0},
		{udpReplyBufferTarget, 32 << 20, 0},
		{4 << 20, 32 << 20, 0},
		{0, 32 << 20, 0},
		{212992, 0, 0},
	} {
		if got := replyBufferRequest(tc[0], tc[1]); got != tc[2] {
			t.Errorf("current=%d limit=%d: request=%d, want %d", tc[0], tc[1], got, tc[2])
		}
	}
}

func TestReplyBufferDirectSocket(t *testing.T) {
	control, err := net.ListenUDP("udp", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	before, err := udpReceiveBufferSize(control)
	if err != nil {
		t.Fatal(err)
	}
	d := newFastDirectOutbound()
	t.Run("forward", func(t *testing.T) {
		request := replyBufferRequest(before, udpReplyBufferLimit())
		raw, err := d.UDP(nil)
		if err != nil {
			t.Fatal(err)
		}
		c := raw.(*fastDirectUDPConn).UDPConn
		defer c.Close()
		got, err := udpReceiveBufferSize(c)
		if err != nil || got < before || (request == 0 && got != before) {
			t.Fatalf("default=%d request=%d effective=%d err=%v", before, request, got, err)
		}
		t.Logf("default=%d request=%d effective=%d", before, request, got)
		if err := c.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: c.LocalAddr().(*net.UDPAddr).Port}
		if _, err := control.WriteToUDP([]byte("test"), addr); err != nil {
			t.Fatal(err)
		}
		var payload [8]byte
		if n, _, err := c.ReadFromUDP(payload[:]); err != nil || string(payload[:n]) != "test" {
			t.Fatalf("reply mismatch: %v", err)
		}
	})
	control.Close()
	prepareUDPReplyBuffer(control)
}
