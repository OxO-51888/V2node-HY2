package officialhy2

import (
	"net"
	"testing"
	"time"

	"github.com/apernet/hysteria/extras/v2/outbounds"
	"github.com/stretchr/testify/require"
)

func TestDirectPeerRoundTrip(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			raw, err := newFastDirectOutbound().UDP(nil)
			require.NoError(t, err)
			direct := raw.(*fastDirectUDPConn)
			defer direct.Close()
			require.NoError(t, direct.SetDeadline(time.Now().Add(3*time.Second)))
			adapter := &fastUDPConnAdapter{conn: direct}
			var peers [2]*net.UDPConn
			for i := range peers {
				c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(host)})
				if err != nil && host == "::1" {
					t.Skipf("IPv6 loopback unavailable: %v", err)
				}
				require.NoError(t, err)
				defer c.Close()
				require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
				peers[i] = c
			}
			var data [8]byte
			for i, index := range []int{0, 0, 1, 0, 1, 1} {
				c := peers[index]
				target := c.LocalAddr().String()
				n, err := adapter.WriteTo([]byte{byte(i)}, target)
				require.NoError(t, err)
				require.Equal(t, 1, n)
				n, from, err := c.ReadFromUDP(data[:])
				require.NoError(t, err)
				require.Equal(t, []byte{byte(i)}, data[:n])
				_, err = c.WriteToUDP(data[:n], from)
				require.NoError(t, err)
				n, got, err := adapter.ReadFrom(data[:])
				require.NoError(t, err)
				require.Equal(t, target, got)
				require.Equal(t, []byte{byte(i)}, data[:n])
			}
			require.NoError(t, adapter.Close())
			_, got, err := adapter.ReadFrom(data[:])
			require.Error(t, err)
			require.Empty(t, got)
		})
	}
}

type wrappedReply struct {
	outbounds.UDPConn
}

func (wrappedReply) ReadFrom([]byte) (int, *outbounds.AddrEx, error) {
	return 0, &outbounds.AddrEx{Host: "example.invalid", Port: 53}, nil
}

func TestAdapterKeepsWrappedRead(t *testing.T) {
	a := fastUDPConnAdapter{conn: wrappedReply{}}
	_, got, err := a.ReadFrom(nil)
	require.NoError(t, err)
	require.Equal(t, "example.invalid:53", got)
}
