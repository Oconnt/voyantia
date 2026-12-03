package closedloop

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"voyantia/state"
)

func deliveryFixture(t *testing.T, cfg Config) (Control, state.Task) {
	t.Helper()
	db, err := state.OpenStore(t.Context(), filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Now().UTC()
	id := Digest([]byte(t.Name()))
	raw, _ := json.Marshal(Snapshot{Destinations: cfg.DestinationVersions()})
	if err = db.EnqueueTasks(t.Context(), []state.Event{{ID: id, AgentID: "sre"}}, []state.TaskSeed{{Tenant: cfg.Tenant, Deadline: now.Add(time.Hour), Snapshot: raw}}, now, 8); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return Control{Config: cfg, Store: db}, task
}
func TestJiraAmbiguousDeliveryReconcilesExistingIssue(t *testing.T) {
	var mu sync.Mutex
	posts := 0
	visible := false
	var checksum string
	jira := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == "POST" {
			posts++
			http.Error(w, "response lost", 502)
			return
		}
		if visible {
			send(w, 200, object{"issues": []object{{"key": "OPS-3", "fields": object{"labels": []string{checksum}}}}})
			return
		}
		send(w, 200, object{"issues": []object{}})
	}))
	defer jira.Close()
	cfg := Config{Tenant: "ops", Channels: map[string]Channel{"jira": {URL: jira.URL, Driver: "jira", Target: "OPS", IssueType: "Task"}, "confluence": {URL: jira.URL, Driver: "adapter"}}}
	c, task := deliveryFixture(t, cfg)
	task.Phase = "closed"
	task.Report = json.RawMessage(`{"summary":"complete"}`)
	task.ReportDigest = Digest(task.Report)
	checksum = "rca-" + task.ReportDigest
	ctx := t.Context()
	now := time.Now().UTC()
	if err := c.Store.SaveTask(ctx, task, now, []string{"jira"}); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		now = now.Add(time.Minute)
		d, err := c.Store.ClaimDelivery(ctx, now, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 3 {
			mu.Lock()
			visible = true
			mu.Unlock()
		}
		id, err := c.deliver(ctx, d)
		if (attempt < 3 && err == nil) || (attempt == 3 && (err != nil || id != "OPS-3")) {
			t.Fatal(attempt, id, err)
		}
		if err = c.Store.FinishDelivery(ctx, d, now, err == nil, id); err != nil {
			t.Fatal(err)
		}
	}
	if posts != 1 {
		t.Fatal("duplicate Jira creates", posts)
	}
}
func TestApprovalCallbackRequiresSignatureAndPlan(t *testing.T) {
	secret := strings.Repeat("k", 32)
	t.Setenv("AX_TEST_SIGN", secret)
	c, task := deliveryFixture(t, Config{Tenant: "ops", Approvers: []string{"oncall"}, ApprovalKeyEnv: "AX_TEST_SIGN", Channels: map[string]Channel{"approval": {Driver: "adapter"}}})
	now := time.Now().UTC()
	a := &state.Approval{ID: "approval-id", Digest: "plan-digest", Expires: now.Add(time.Minute)}
	task.Approval = a
	task.Phase = "waiting_approval"
	task.Sandbox = "suspended"
	if err := c.Store.SaveTask(t.Context(), task, now, nil); err != nil {
		t.Fatal(err)
	}
	post := func(actor, digest string, when time.Time, sign bool) int {
		d := Decision{Tenant: "ops", Task: task.ID, Approval: a.ID, Digest: digest, Actor: actor, Decision: "approved"}
		b, _ := json.Marshal(d)
		r := httptest.NewRequest("POST", "/v1/ax/approvals", bytes.NewReader(b))
		stamp := fmt.Sprint(when.Unix())
		r.Header.Set("X-AX-Timestamp", stamp)
		if sign {
			m := hmac.New(sha256.New, []byte(secret))
			fmt.Fprintf(m, "%s.", stamp)
			m.Write(b)
			r.Header.Set("X-AX-Signature", hex.EncodeToString(m.Sum(nil)))
		}
		w := httptest.NewRecorder()
		c.ApprovalHTTP(w, r)
		return w.Code
	}
	for _, test := range []struct {
		actor, digest string
		age           time.Duration
		sign          bool
		code          int
	}{{"oncall", a.Digest, 0, false, 401}, {"oncall", a.Digest, -time.Hour, true, 401}, {"oncall", "changed", 0, true, 409}, {"unlisted", a.Digest, 0, true, 409}, {"oncall", a.Digest, 0, true, 200}, {"oncall", a.Digest, 0, true, 200}} {
		if got := post(test.actor, test.digest, now.Add(test.age), test.sign); got != test.code {
			t.Fatal(test, got)
		}
	}
}

func TestFeishuSignedApproval(t *testing.T) {
	const key = "provider-encryption-key"
	t.Setenv("AX_TEST_FEISHU_ENCRYPT", key)
	t.Setenv("AX_TEST_FEISHU_VERIFY", "verification-token")
	ch := Channel{Driver: "feishu", AppID: "app", Target: "chat", TenantKey: "provider-tenant", EncryptEnv: "AX_TEST_FEISHU_ENCRYPT", VerifyEnv: "AX_TEST_FEISHU_VERIFY"}
	c, task := deliveryFixture(t, Config{Tenant: "tenant", Approvers: []string{"ou-oncall"}, Channels: map[string]Channel{"approval": ch}})
	now := time.Now().UTC()
	task.Phase = "waiting_approval"
	task.Approval = &state.Approval{ID: "approval", Digest: "digest", Expires: now.Add(time.Minute)}
	if err := c.Store.SaveTask(t.Context(), task, now, nil); err != nil {
		t.Fatal(err)
	}
	post := func(actor, signature string) int {
		input := object{"schema": "2.0", "header": object{"event_type": "card.action.trigger", "event_id": "event", "tenant_key": ch.TenantKey, "token": "verification-token", "app_id": ch.AppID}, "event": object{"operator": object{"tenant_key": ch.TenantKey, "open_id": actor}, "context": object{"open_chat_id": ch.Target}, "action": object{"value": Decision{Tenant: "tenant", Task: task.ID, Approval: "approval", Digest: "digest", Actor: "ignored", Decision: "approved"}}}}
		plain, _ := json.Marshal(input)
		n := aes.BlockSize - len(plain)%aes.BlockSize
		plain = append(plain, bytes.Repeat([]byte{byte(n)}, n)...)
		sum := sha256.Sum256([]byte(key))
		block, err := aes.NewCipher(sum[:])
		if err != nil {
			t.Fatal(err)
		}
		iv := make([]byte, aes.BlockSize)
		if _, err = rand.Read(iv); err != nil {
			t.Fatal(err)
		}
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(plain, plain)
		b, _ := json.Marshal(object{"encrypt": base64.StdEncoding.EncodeToString(append(iv, plain...))})
		ts := fmt.Sprint(now.Unix())
		r := httptest.NewRequest("POST", "/v1/ax/approvals/feishu", bytes.NewReader(b))
		r.Header.Set("X-Lark-Request-Nonce", "nonce")
		r.Header.Set("X-Lark-Request-Timestamp", ts)
		if signature == "valid" {
			v := sha256.Sum256([]byte(ts + "nonce" + key + string(b)))
			signature = hex.EncodeToString(v[:])
		}
		r.Header.Set("X-Lark-Signature", signature)
		w := httptest.NewRecorder()
		c.FeishuHTTP(w, r)
		return w.Code
	}
	for _, test := range []struct {
		actor, sig string
		want       int
	}{{"ou-oncall", "invalid", 401}, {"other", "valid", 409}, {"ou-oncall", "valid", 200}, {"ou-oncall", "valid", 200}} {
		if got := post(test.actor, test.sig); got != test.want {
			t.Fatal(test, got)
		}
	}
}

func TestCancelFencesPendingApproval(t *testing.T) {
	c, task := deliveryFixture(t, Config{Tenant: "ops", Approvers: []string{"sre"}})
	now := time.Now().UTC()
	task.Phase = "waiting_approval"
	task.Approval = &state.Approval{ID: "a", Digest: "plan", Expires: now.Add(time.Hour)}
	if err := c.Store.SaveTask(t.Context(), task, now, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(t.Context(), task.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := c.Decide(t.Context(), task.ID, "a", "plan", "sre", "approved", now); err == nil {
		t.Fatal("approval revived cancelled task")
	}
	updated, err := c.Store.Task(t.Context(), task.ID)
	if err != nil || updated.Phase != "reporting" || updated.CancelledAt == nil || updated.Approval.Decision != "revoked" {
		t.Fatal(updated, err)
	}
}
