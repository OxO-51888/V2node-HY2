package node

import (
	"context"
	"time"

	panel "github.com/OxO-51888/V2node-HY2/api/v2board"
	log "github.com/sirupsen/logrus"
)

func (c *Controller) reportUserTrafficTask(ctx context.Context) error {
	info := c.currentInfo()
	reportMin := 0
	if info != nil && info.Common != nil && info.Common.BaseConfig != nil {
		reportMin = info.Common.BaseConfig.NodeReportMinTraffic
	}
	stepCtx, cancel := panelRequestContext(ctx)
	defer cancel()
	err := c.apiClient.FlushTrafficLimit(stepCtx, func() ([]panel.UserTraffic, error) {
		return c.server.GetUserTrafficSlice(c.tag, reportMin)
	}, func(rows []panel.UserTraffic) error {
		return c.server.CommitUserTrafficSlice(c.tag, rows)
	}, c.revokeReportedUsers, 200)
	if err != nil {
		log.WithFields(log.Fields{"tag": c.tag, "err": err}).Warn("Traffic unconfirmed; retain pending batch and retry")
	}
	return nil
}

func (c *Controller) reportHeartbeat(ctx context.Context) error {
	if err := c.syncDevices(ctx); err != nil && ctx.Err() == nil {
		log.WithFields(log.Fields{"tag": c.tag, "err": err}).Warn("Online heartbeat unconfirmed")
		// Back off on this node only. Never replay a saved request body.
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			c.limiter.RetryDevices()
		}
	}
	return nil
}

func (c *Controller) syncDevices(ctx context.Context) error {
	if c.apiClient.AliveVersion() == 0 {
		step, cancel := panelRequestContext(ctx)
		_, err := c.apiClient.GetUserAlive(step)
		cancel()
		if err != nil {
			return err
		}
	}
	snapshot := c.limiter.Snapshot()
	step, cancel := panelRequestContext(ctx)
	err := c.apiClient.ReportNodeOnlineUsers(step, snapshot.Users)
	cancel()
	if err != nil {
		return err
	}
	step, cancel = panelRequestContext(ctx)
	alive, err := c.apiClient.GetUserAlive(step)
	cancel()
	if err == nil {
		c.limiter.RefreshDevices(snapshot, alive)
	}
	return err
}

func (c *Controller) revokeReportedUsers(ids []int) error {
	if len(ids) == 0 {
		return nil
	}
	c.syncUsersAccess.Lock()
	defer c.syncUsersAccess.Unlock()
	c.userGeneration++
	revoked := make(map[int]bool, len(ids))
	for _, id := range ids {
		revoked[id] = true
	}
	kept := make([]panel.UserInfo, 0, len(c.userList))
	deleted := make([]panel.UserInfo, 0, len(ids))
	for _, u := range c.userList {
		if revoked[u.Id] {
			deleted = append(deleted, u)
		} else {
			kept = append(kept, u)
		}
	}
	if err := c.server.DelUsers(deleted, c.tag, c.currentInfo()); err != nil {
		return err
	}
	c.limiter.UpdateUser(c.tag, nil, deleted, nil)
	c.userList = kept
	c.apiClient.InvalidateUsers()
	return nil
}

func compareUserList(old, new []panel.UserInfo) (deleted, added, modified []panel.UserInfo) {
	oldMap := make(map[string]panel.UserInfo, len(old))
	for _, u := range old {
		oldMap[u.Uuid] = u
	}
	for _, u := range new {
		if o, ok := oldMap[u.Uuid]; !ok {
			added = append(added, u)
		} else {
			if o.SpeedLimit != u.SpeedLimit || o.DeviceLimit != u.DeviceLimit {
				modified = append(modified, u)
			}
			delete(oldMap, u.Uuid)
		}
	}
	for _, o := range oldMap {
		deleted = append(deleted, o)
	}
	return deleted, added, modified
}
