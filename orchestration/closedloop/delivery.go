package closedloop

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"voyantia/state"
)

// Connectors own the external object for a stable delivery key. A PUT can be replayed after loss of the receipt.
func (c *Control) deliver(ctx context.Context, d state.Delivery) (string, error) {
	ch, ok := c.Config.Channels[d.Channel]
	if !ok {
		return "", errors.New("channel unavailable")
	}
	t, err := c.Store.Task(ctx, d.TaskID)
	if err != nil {
		return "", err
	}
	snap, err := snapshot(t)
	if err != nil {
		return "", err
	}
	if snap.Destinations[d.Channel] != c.Config.DestinationVersions()[d.Channel] {
		return "", errors.New("delivery destination changed")
	}
	if t.Tenant != c.Config.Tenant {
		return "", ErrConflict
	}
	body := object{"tenant": t.Tenant, "task": t.ID, "channel": d.Channel, "key": d.Key, "report": t.Report, "report_digest": Digest(t.Report), "version": 1}
	if d.Channel == "approval" {
		if t.Approval == nil {
			return "", ErrConflict
		}
		if t.Approval.Decision != "" || !time.Now().Before(t.Approval.Expires) {
			return "superseded", nil
		}
		var cp Checkpoint
		if err = json.Unmarshal(t.Checkpoint, &cp); err != nil {
			return "", err
		}
		callbackBase := c.Config.DashboardURL
		if callbackBase == "" {
			callbackBase = c.Config.API
		}
		body = object{"tenant": t.Tenant, "task": t.ID, "key": d.Key, "channel": d.Channel, "plan": cp.Plan, "approval": t.Approval, "callback": strings.TrimRight(callbackBase, "/") + "/v1/ax/approvals"}
	}
	if ch.Driver != "" && ch.Driver != "adapter" {
		return c.nativeDelivery(ctx, ch, d, t)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "PUT", ch.URL+"/"+Digest([]byte(d.Key)), bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+os.Getenv(ch.TokenEnv))
	req.Header.Set("Idempotency-Key", d.Key)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("connector unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", errors.New("connector rejected delivery")
	}
	var receipt struct {
		ID string `json:"id"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&receipt)
	if err != nil || receipt.ID == "" || len(receipt.ID) > 512 {
		return "", errors.New("missing connector receipt")
	}
	return receipt.ID, nil
}
func (c *Control) RunDeliveries(ctx context.Context) {
	for ctx.Err() == nil {
		d, err := c.Store.ClaimDelivery(ctx, time.Now(), time.Minute)
		if err == nil {
			deliveryCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			receipt, sendErr := c.deliver(deliveryCtx, d)
			cancel()
			if sendErr != nil {
				c.Log.Warn("AX delivery pending", "task", d.TaskID, "channel", d.Channel, "attempt", d.Attempts)
			}
			err = c.Store.FinishDelivery(ctx, d, time.Now(), sendErr == nil, receipt)
			if err == nil {
				continue
			}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			c.Log.Warn("AX outbox unavailable", "error", err)
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return
		}
	}
}
