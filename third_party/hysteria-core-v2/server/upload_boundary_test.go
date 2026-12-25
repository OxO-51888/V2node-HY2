package server

import (
	"bytes"
	"errors"
	"testing"
)

func TestUploadBoundaryAndRevocation(t *testing.T) {
	data := bytes.Repeat([]byte{0x42}, 2*copyBufferSize+7)
	for _, deny := range []int{1, 2, 3, 0} {
		var written bytes.Buffer
		calls := 0
		err := copyWithPool(&written, bytes.NewReader(data), func(n uint64) bool {
			calls++
			if n == 0 || n > copyBufferSize || written.Len() != (calls-1)*copyBufferSize {
				t.Fatalf("unexpected approval %d: size=%d written=%d", calls, n, written.Len())
			}
			return calls != deny
		}, &uploadBufPool)
		want := len(data)
		if deny != 0 {
			want = (deny - 1) * copyBufferSize
			if !errors.Is(err, errDisconnect) || calls != deny {
				t.Fatalf("denied chunk %d: calls=%d err=%v", deny, calls, err)
			}
		} else if err != nil || calls != 3 {
			t.Fatalf("normal upload: calls=%d err=%v", calls, err)
		}
		if !bytes.Equal(written.Bytes(), data[:want]) {
			t.Fatalf("denied chunk %d: wrote %d bytes, want %d", deny, written.Len(), want)
		}
	}
}
