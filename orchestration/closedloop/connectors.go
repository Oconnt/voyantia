package closedloop

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"voyantia/state"
)

func (ch Channel) request(ctx context.Context, method, path, token string, in, out any) error {
	var b []byte
	var err error
	if in != nil {
		b, err = json.Marshal(in)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(ch.URL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		if ch.User != "" {
			req.SetBasicAuth(ch.User, token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	client := &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("connector transport unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apiError(resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
func (c *Control) nativeDelivery(ctx context.Context, ch Channel, d state.Delivery, t state.Task) (string, error) {
	if ch.Driver == "feishu" {
		return c.sendCard(ctx, ch, d, t)
	}
	token := os.Getenv(ch.TokenEnv)
	label := "voyantia-" + t.ID
	title := "Voyantia RCA " + t.ID + " v1"
	content := string(t.Report)
	switch ch.Driver {
	case "jira":
		var lookup struct {
			Issues []struct {
				Key    string
				Fields struct{ Labels []string }
			}
		}
		checksum := "rca-" + t.ReportDigest
		jql := "project = " + ch.Target + " AND labels = " + label
		err := ch.request(ctx, "GET", "/rest/api/3/search/jql?"+url.Values{"jql": {jql}, "fields": {"labels"}, "maxResults": {"2"}}.Encode(), token, nil, &lookup)
		if err != nil {
			return "", err
		}
		if len(lookup.Issues) == 1 && lookup.Issues[0].Key != "" {
			if !slices.Contains(lookup.Issues[0].Fields.Labels, checksum) {
				return "", errors.New("Jira checksum differs")
			}
			return lookup.Issues[0].Key, nil
		}
		if len(lookup.Issues) > 1 {
			return "", ErrConflict
		}
		fields := object{"project": object{"key": ch.Target}, "issuetype": object{"name": ch.IssueType}, "summary": title, "labels": []string{label, checksum}, "description": object{"type": "doc", "version": 1, "content": []object{{"type": "paragraph", "content": []object{{"type": "text", "text": content}}}}}}
		var created struct{ Key string }
		err = c.createExternal(ctx, ch, d, "/rest/api/3/issue", token, object{"fields": fields}, &created)
		if err == nil && created.Key == "" {
			err = errors.New("missing Jira issue key")
		}
		return created.Key, err
	case "confluence":
		var lookup struct {
			Results []struct {
				ID, Title, SpaceID string
				Body               struct{ Storage struct{ Value string } }
			}
		}
		path := "/wiki/api/v2/pages"
		err := ch.request(ctx, "GET", path+"?"+url.Values{"space-id": {ch.Target}, "body-format": {"storage"}, "title": {title}, "status": {"current"}, "limit": {"2"}}.Encode(), token, nil, &lookup)
		if err != nil {
			return "", err
		}
		if len(lookup.Results) > 0 {
			if len(lookup.Results) == 1 && lookup.Results[0].Title == title && lookup.Results[0].SpaceID == ch.Target && lookup.Results[0].ID != "" {
				if !strings.Contains(lookup.Results[0].Body.Storage.Value, "SHA-256 "+t.ReportDigest) {
					return "", errors.New("Confluence checksum differs")
				}
				return lookup.Results[0].ID, nil
			}
			return "", ErrConflict
		}
		payload := object{"spaceId": ch.Target, "status": "current", "title": title, "body": object{"representation": "storage", "value": "<p>SHA-256 " + t.ReportDigest + "</p><pre>" + html.EscapeString(content) + "</pre>"}}
		var created struct{ ID string }
		err = c.createExternal(ctx, ch, d, path, token, payload, &created)
		if err == nil && created.ID == "" {
			err = errors.New("missing Confluence page ID")
		}
		return created.ID, err
	}
	return "", errors.New("unknown connector")
}

// Jira and Confluence don't promise an idempotent POST. After an ambiguous response,
// retries only search for the original object. A definitive rejection permits a fresh POST.
func (c *Control) createExternal(ctx context.Context, ch Channel, d state.Delivery, path, token string, body, out any) error {
	if d.Receipt != "" {
		return errors.New("waiting for external object reconciliation")
	}
	if err := c.Store.MarkDelivery(ctx, d, "create_pending"); err != nil {
		return err
	}
	err := ch.request(ctx, "POST", path, token, body, out)
	if hasStatus(err, 400) || hasStatus(err, 401) || hasStatus(err, 403) || hasStatus(err, 429) {
		d.Receipt = "create_pending"
		if markErr := c.Store.MarkDelivery(ctx, d, ""); markErr != nil {
			return markErr
		}
	}
	return err
}

func (c *Control) sendCard(ctx context.Context, ch Channel, d state.Delivery, t state.Task) (string, error) {
	var auth struct {
		Code  int
		Token string `json:"tenant_access_token"`
	}
	if err := ch.request(ctx, "POST", "/auth/v3/tenant_access_token/internal", "", object{"app_id": ch.AppID, "app_secret": os.Getenv(ch.TokenEnv)}, &auth); err != nil || auth.Code != 0 || auth.Token == "" {
		return "", errors.New("Feishu authorization unavailable")
	}
	title := "事故结案"
	detail := t.Outcome + "\n事故 " + t.ID
	var actions []object
	if d.Channel == "approval" {
		var cp Checkpoint
		if err := json.Unmarshal(t.Checkpoint, &cp); err != nil || cp.Plan == nil {
			return "", ErrConflict
		}
		p := cp.Plan
		title = "生产变更审批"
		target := p.Rule.Namespace + "/" + p.Rule.Deployment + " · " + p.Rule.Container
		if p.Rule.TargetDriver == "http" {
			target = p.Rule.Deployment + " · " + p.Rule.TargetURL
		}
		detail = fmt.Sprintf("%s\n%s → %s\n最低请求率 %.2f，最高错误比例 %.4f，连续 %d 个窗口\n到期 %s\n计划摘要 %s", target, p.Target.Image, p.Rule.RestoreImage, p.Rule.MinRate, p.Rule.MaxError, p.Rule.Windows, p.Expires.Format(time.RFC3339), t.Approval.Digest)
		for _, button := range []struct{ text, decision string }{{"批准", "approved"}, {"拒绝", "denied"}} {
			value := Decision{Tenant: t.Tenant, Task: t.ID, Approval: t.Approval.ID, Digest: t.Approval.Digest, Decision: button.decision}
			actions = append(actions, object{"tag": "button", "text": object{"tag": "plain_text", "content": button.text}, "value": value})
		}
	}
	elements := []object{{"tag": "div", "text": object{"tag": "plain_text", "content": detail}}}
	if len(actions) > 0 {
		elements = append(elements, object{"tag": "action", "actions": actions})
	}
	if c.Config.DashboardURL != "" {
		elements = append(elements, object{"tag": "action", "actions": []object{{"tag": "button", "text": object{"tag": "plain_text", "content": "查看事故"}, "url": strings.TrimRight(c.Config.DashboardURL, "/") + "/ui/incidents.html?id=" + t.ID}}})
	}
	card, err := json.Marshal(object{"header": object{"template": "blue", "title": object{"tag": "plain_text", "content": title}}, "elements": elements})
	if err != nil {
		return "", err
	}
	stamp := time.Now().UTC()
	if d.Receipt == "" {
		if err = c.Store.MarkDelivery(ctx, d, stamp.Format(time.RFC3339Nano)); err != nil {
			return "", err
		}
	} else {
		first, err := time.Parse(time.RFC3339Nano, d.Receipt)
		if err != nil || time.Since(first) > 55*time.Minute {
			return "", errors.New("Feishu deduplication window elapsed")
		}
	}
	var result struct {
		Code int
		Data struct {
			ID string `json:"message_id"`
		}
	}
	err = ch.request(ctx, "POST", "/im/v1/messages?receive_id_type=chat_id", auth.Token, object{"receive_id": ch.Target, "msg_type": "interactive", "content": string(card), "uuid": Digest([]byte(d.Key))[:32]}, &result)
	if err != nil {
		return "", err
	}
	if result.Code != 0 || result.Data.ID == "" {
		return "", errors.New("Feishu card not acknowledged")
	}
	return result.Data.ID, nil
}

// Only authenticated provider fields supply the actor. Button values bind the task and immutable plan.
func (c *Control) FeishuHTTP(w http.ResponseWriter, r *http.Request) {
	ch := c.Config.Channels["approval"]
	if ch.Driver != "feishu" {
		send(w, 404, "channel unavailable")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 65536))
	if err != nil {
		send(w, 400, "invalid body")
		return
	}
	var envelope struct{ Encrypt string }
	if json.Unmarshal(body, &envelope) != nil || envelope.Encrypt == "" {
		send(w, 401, "encrypted callback required")
		return
	}
	key := os.Getenv(ch.EncryptEnv)
	verify := os.Getenv(ch.VerifyEnv)
	if key == "" || verify == "" {
		send(w, 503, "channel unavailable")
		return
	}
	data, err := larkevent.EventDecrypt(envelope.Encrypt, key)
	var msg struct {
		Type, Token, Challenge string
		Header                 struct {
			Token   string
			EventID string `json:"event_id"`
			Kind    string `json:"event_type"`
			Tenant  string `json:"tenant_key"`
			App     string `json:"app_id"`
		}
		Event struct {
			Operator struct {
				OpenID string `json:"open_id"`
				Tenant string `json:"tenant_key"`
			}
			Action  struct{ Value Decision }
			Context struct {
				Chat string `json:"open_chat_id"`
			}
		}
	}
	if err != nil || json.Unmarshal(data, &msg) != nil {
		send(w, 401, "invalid callback")
		return
	}
	if msg.Type == "url_verification" && msg.Challenge != "" && hmac.Equal([]byte(msg.Token), []byte(verify)) {
		send(w, 200, object{"challenge": msg.Challenge})
		return
	}
	ts, nonce := r.Header.Get("X-Lark-Request-Timestamp"), r.Header.Get("X-Lark-Request-Nonce")
	sec, err := strconv.ParseInt(ts, 10, 64)
	now := time.Now().UTC()
	if err != nil || nonce == "" || sec < now.Unix()-300 || sec > now.Unix()+30 || !hmac.Equal([]byte(larkevent.Signature(ts, nonce, key, string(body))), []byte(r.Header.Get("X-Lark-Signature"))) || !hmac.Equal([]byte(msg.Header.Token), []byte(verify)) {
		send(w, 401, "invalid callback")
		return
	}
	d := msg.Event.Action.Value
	if msg.Header.Kind != "card.action.trigger" || msg.Header.EventID == "" || msg.Header.Tenant != ch.TenantKey || msg.Header.App != ch.AppID || msg.Event.Operator.Tenant != ch.TenantKey || msg.Event.Context.Chat != ch.Target || d.Tenant != c.Config.Tenant || msg.Event.Operator.OpenID == "" {
		send(w, 403, "callback out of scope")
		return
	}
	err = c.Decide(r.Context(), d.Task, d.Approval, d.Digest, msg.Event.Operator.OpenID, d.Decision, now)
	if err != nil {
		send(w, 409, "decision rejected")
		return
	}
	send(w, 200, object{"toast": object{"type": "success", "content": "审批决定已登记"}})
}
