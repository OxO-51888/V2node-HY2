package server

import (
	"errors"
	"io"
	"sync"
	"time"
)

var errDisconnect = errors.New("traffic logger requested disconnect")

const copyBufferSize = 32 * 1024

var copyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, copyBufferSize)
		return &b
	},
}

var uploadBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 2*copyBufferSize)
		return &b
	},
}

func copyBufferLog(dst io.Writer, src io.Reader, log func(n uint64) bool) error {
	return copyWithPool(dst, src, log, &copyBufPool)
}

func copyWithPool(dst io.Writer, src io.Reader, log func(n uint64) bool, pool *sync.Pool) error {
	bufp := pool.Get().(*[]byte)
	buf := *bufp
	defer pool.Put(bufp)

	for {
		nr, er := src.Read(buf)
		// Drain available QUIC data in one read, but retain the existing
		// accounting and revocation boundary before each outbound write.
		for start := 0; start < nr; start += copyBufferSize {
			chunk := buf[start:min(start+copyBufferSize, nr)]
			if !log(uint64(len(chunk))) {
				// Log returns false, which means that the client should be disconnected
				return errDisconnect
			}
			_, ew := dst.Write(chunk)
			if ew != nil {
				return ew
			}
		}
		if er != nil {
			if er == io.EOF {
				// EOF should not be considered as an error
				return nil
			}
			return er
		}
	}
}

func copyTwoWayEx(id string, serverRw, remoteRw io.ReadWriter, l TrafficLogger, stats *StreamStats) error {
	errChan := make(chan error, 2)
	go func() {
		errChan <- copyBufferLog(serverRw, remoteRw, func(n uint64) bool {
			if stats != nil {
				stats.LastActiveTime.Store(time.Now())
				stats.Rx.Add(n)
			}
			return l.LogTraffic(id, 0, n)
		})
	}()
	go func() {
		errChan <- copyWithPool(remoteRw, serverRw, func(n uint64) bool {
			if stats != nil {
				stats.LastActiveTime.Store(time.Now())
				stats.Tx.Add(n)
			}
			return l.LogTraffic(id, n, 0)
		}, &uploadBufPool)
	}()
	// Block until one of the two goroutines returns
	return <-errChan
}

// copyTwoWay is the "fast-path" version of copyTwoWayEx that does not log traffic or update stream stats.
// It uses the built-in io.Copy instead of our own copyBufferLog.
func copyTwoWay(serverRw, remoteRw io.ReadWriter) error {
	errChan := make(chan error, 2)
	go func() {
		_, err := io.Copy(serverRw, remoteRw)
		errChan <- err
	}()
	go func() {
		_, err := io.Copy(remoteRw, serverRw)
		errChan <- err
	}()
	// Block until one of the two goroutines returns
	return <-errChan
}
