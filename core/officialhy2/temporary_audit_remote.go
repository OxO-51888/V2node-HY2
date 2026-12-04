package officialhy2

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	log "github.com/sirupsen/logrus"
)

type temporaryAuditRemoteConfig struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	CA    string `json:"ca_pem"`
}

func (c *temporaryAuditRemoteConfig) client() (*http.Client, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.Path != "/v1/audit" || len(c.Token) != 64 ||
		len(c.CA) > 8192 {
		return nil, errors.New("invalid remote audit destination")
	}
	if _, err := hex.DecodeString(c.Token); err != nil {
		return nil, errors.New("invalid remote audit authentication")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(c.CA)) {
		return nil, errors.New("invalid remote audit trust certificate")
	}
	return &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			MaxIdleConns:    1, MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second,
			TLSHandshakeTimeout: 2 * time.Second, ResponseHeaderTimeout: 2 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

type temporaryAuditBatch struct {
	ID      string                 `json:"id"`
	BatchID string                 `json:"batch_id"`
	Records []temporaryAuditRecord `json:"records"`
	Status  temporaryAuditStatus   `json:"status"`
}

func (a *temporaryAudit) postBatch(client *http.Client, b temporaryAuditBatch) bool {
	body, err := json.Marshal(b)
	if err != nil {
		return false
	}
	req, err := http.NewRequest(http.MethodPost, a.cfg.Remote.URL, bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Remote.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return false // Never print transport errors containing destination/auth details.
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false
	}
	var ack struct {
		BatchID  string `json:"batch_id"`
		Accepted int    `json:"accepted"`
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&ack) == nil &&
		ack.BatchID == b.BatchID && ack.Accepted == len(b.Records)
}

// Only this worker performs network I/O; no audit files are opened on the node.
func (a *temporaryAudit) remoteLoop(client *http.Client) {
	defer close(a.done)
	defer client.CloseIdleConnections()
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		a.stop("remote_init_error")
		return
	}
	prefix := hex.EncodeToString(random)
	var seq uint64
	status := temporaryAuditStatus{ID: a.cfg.ID, StartsAt: a.cfg.StartsAt, EndsAt: a.cfg.EndsAt, State: "active"}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	timer := time.NewTimer(time.Until(a.deadline))
	defer timer.Stop()
	batch := temporaryAuditBatch{ID: a.cfg.ID, Records: make([]temporaryAuditRecord, 0, 128)}
	var shutdownAt time.Time
	stopping := func() bool {
		if !a.stopped.Load() {
			return false
		}
		if shutdownAt.IsZero() {
			shutdownAt = time.Now().Add(5 * time.Second)
		}
		return true
	}
	flush := func() bool {
		if batch.BatchID == "" {
			seq++
			status.Updated = time.Now().UTC()
			status.Dropped, status.Invalid = a.dropped.Load(), a.invalid.Load()
			status.Incomplete = status.Dropped > 0
			status.State = "active"
			if a.stopped.Load() {
				a.mu.RLock()
				status.State = a.reason
				a.mu.RUnlock()
			} else if time.Now().Before(a.start) {
				status.State = "scheduled"
			}
			batch.BatchID = fmt.Sprintf("%s-%d", prefix, seq)
			batch.Status = status
		}
		// Keep the identical batch and ID after an ambiguous acknowledgement.
		if !a.postBatch(client, batch) {
			return false
		}
		status.Written += uint64(len(batch.Records))
		for _, r := range batch.Records {
			b, _ := json.Marshal(r)
			status.Bytes += int64(len(b)) + 1
		}
		batch.BatchID = ""
		batch.Records = batch.Records[:0]
		return true
	}
	for {
		if stopping() && !time.Now().Before(shutdownAt) {
			a.dropped.Add(uint64(len(batch.Records)))
			for range a.queue {
				a.dropped.Add(1)
			}
			log.Warn("Temporary audit remote drain timed out; unsent metadata discarded, proxy unaffected")
			return
		}
		if batch.BatchID != "" || len(batch.Records) == 128 {
			if !flush() {
				select {
				case <-tick.C:
				case <-timer.C:
					a.stop("expired")
				}
			}
			continue
		}
		select {
		case r, ok := <-a.queue:
			if !ok {
				if flush() {
					return
				}
				continue
			}
			batch.Records = append(batch.Records, r)
		case <-tick.C:
			flush()
		case <-timer.C:
			a.stop("expired")
		}
	}
}
