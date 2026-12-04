package closedloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
	"voyantia/skills"
	"voyantia/state"
)

// The Kubernetes double persists created resources and commits a patch while losing its reply.
type clusterFixture struct {
	sync.Mutex
	t             *testing.T
	resources     map[string]object
	policy        object
	image, action string
	pods, patches int
}

func (f *clusterFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	if r.Header.Get("Authorization") != "Bearer controller" {
		f.t.Error("unexpected Kubernetes credential")
	}
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/networkpolicies"):
		send(w, 200, object{"items": []object{f.policy}})
	case strings.HasSuffix(path, "/tokenreviews"):
		var req struct{ Spec struct{ Token string } }
		_ = json.NewDecoder(r.Body).Decode(&req)
		send(w, 200, object{"status": object{"authenticated": true, "audiences": []string{"voyantia-ax"}, "user": object{"username": "system:serviceaccount:voyantia-tasks:voyantia-sandbox", "extra": object{"authentication.kubernetes.io/pod-uid": []string{req.Spec.Token}}}}})
	case strings.HasSuffix(path, "/deployments/checkout"):
		if r.Method == "PATCH" {
			var ops []object
			if err := json.NewDecoder(r.Body).Decode(&ops); err != nil {
				f.t.Error(err)
			}
			versionTest := false
			for _, op := range ops {
				switch op["path"] {
				case "/metadata/resourceVersion":
					versionTest = op["op"] == "test" && op["value"] == "1"
				case "/spec/template/spec/containers/0/image":
					if op["op"] == "replace" {
						f.image = op["value"].(string)
					}
				case "/metadata/annotations/voyantia.io~1action":
					f.action = op["value"].(string)
				}
			}
			if !versionTest || f.action == "" {
				f.t.Error("unfenced write")
			}
			f.patches++
			http.Error(w, "lost upstream acknowledgement", 502)
			return
		}
		send(w, 200, object{"metadata": object{"uid": "target-1", "resourceVersion": strconv.Itoa(f.patches + 1), "generation": 1, "annotations": object{"voyantia.io/action": f.action}}, "spec": object{"replicas": 1, "template": object{"spec": object{"containers": []object{{"name": "app", "image": f.image}}}}}, "status": object{"observedGeneration": 1, "readyReplicas": 1, "updatedReplicas": 1, "availableReplicas": 1}})
	default:
		switch r.Method {
		case "POST":
			var obj object
			if err := json.NewDecoder(r.Body).Decode(&obj); err != nil {
				f.t.Error(err)
				return
			}
			m := obj["metadata"].(map[string]any)
			name := m["name"].(string)
			uid := name
			if strings.HasSuffix(path, "/pods") {
				f.pods++
				uid = fmt.Sprintf("pod-%d", f.pods)
				spec := obj["spec"].(map[string]any)
				if spec["automountServiceAccountToken"] != false || len(spec["containers"].([]any)) != 2 {
					f.t.Error("incorrect sandbox spec")
				}
			}
			m["uid"] = uid
			obj["status"] = object{"phase": "Running"}
			f.resources[path+"/"+name] = obj
			send(w, 201, obj)
		case "GET":
			obj, ok := f.resources[path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			send(w, 200, obj)
		case "DELETE":
			var opt struct{ Preconditions struct{ UID string } }
			_ = json.NewDecoder(r.Body).Decode(&opt)
			if f.resources[path]["metadata"].(map[string]any)["uid"] != opt.Preconditions.UID {
				f.t.Error("missing cleanup fence")
			}
			delete(f.resources, path)
			send(w, 200, object{})
		}
	}
}
func TestPodWorkflow(t *testing.T) {
	for _, scenario := range []string{"recovery", "denied", "expired", "target_changed", "low_traffic", "missing_metrics"} {
		t.Run(scenario, func(t *testing.T) { exercisePods(t, scenario) })
	}
}
func exercisePods(t *testing.T, scenario string) {
	b, err := os.ReadFile("../../deploy/ax/egress.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := &clusterFixture{t: t, resources: map[string]object{}, image: "bad:v2"}
	if err = yaml.Unmarshal(b, &f.policy); err != nil {
		t.Fatal(err)
	}
	k := httptest.NewServer(f)
	defer k.Close()
	dir := t.TempDir()
	ctrlFile := filepath.Join(dir, "controller-token")
	if err = os.WriteFile(ctrlFile, []byte("controller"), 0600); err != nil {
		t.Fatal(err)
	}
	root := t.Context()
	store, err := state.OpenStore(root, filepath.Join(dir, "platform.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := Config{Namespace: "voyantia-tasks", ControlNamespace: "voyantia-system", Tenant: "ops", MaxPods: 1, Approvers: []string{"sre"}, Rules: map[string]Rule{"checkout": {Namespace: "stage", Deployment: "checkout", Container: "app", RestoreImage: "good@sha256:" + strings.Repeat("a", 64), MinRate: 1, MaxError: .01, IntervalSeconds: 1, Windows: 2, MaxRounds: 3, ApprovalMinutes: 5}}}
	kube := &Kubernetes{k.URL, k.Client(), ctrlFile}
	c := Control{Config: cfg, Store: store, Executor: &kubeExecutor{kube, cfg}, kubeTarget: kube, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Running: func(string) bool { return true }, Generate: func(context.Context, Snapshot, string) (string, error) {
		return `{"summary":"错误率升高","impact":"checkout","facts":[{"text":"当前版本发生错误","evidence_ids":["metrics.current","deployment"]}],"hypotheses":[],"actions":["复检错误率"],"gaps":[],"request_restore":true}`, nil
	}}
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.Lock()
		defer f.Unlock()
		if scenario == "missing_metrics" {
			http.Error(w, "unavailable", 503)
			return
		}
		v := "20"
		if scenario == "low_traffic" && f.action != "" {
			v = "0.1"
		}
		if strings.Contains(r.URL.Query().Get("query"), "status=") {
			v = "0.1"
			if f.action != "" {
				v = "0.001"
			}
		}
		send(w, 200, object{"status": "success", "data": object{"resultType": "vector", "result": []object{{"metric": object{}, "value": []any{time.Now().Unix(), v}}}}})
	}))
	defer prom.Close()
	c.Metrics, err = skills.NewPrometheus(prom.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	id := Digest([]byte("key"))
	snapshot := Snapshot{Service: "checkout", Revision: 1, Image: "registry/agent@sha256:" + strings.Repeat("1", 64), Rule: cfg.Rules["checkout"], Channels: []string{"jira", "confluence", "im"}}
	raw, _ := json.Marshal(snapshot)
	event := state.Event{ID: id, AgentID: "sre", Tenant: "ops", EventType: "alert", Status: "firing", Service: "checkout", StartedAt: now}
	seed := state.TaskSeed{Tenant: "ops", Snapshot: raw, Deadline: now.Add(time.Hour)}
	for range 2 {
		if err = store.EnqueueTasks(root, []state.Event{event}, []state.TaskSeed{seed}, now, 10); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = store.ClaimFor(root, "sre", now, time.Minute); !errors.Is(err, state.ErrNotFound) {
		t.Fatal("legacy executor claimed managed task", err)
	}
	task := func() state.Task {
		t.Helper()
		v, err := store.Task(root, id)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	tick := func() {
		t.Helper()
		if err := c.reconcile(root, task(), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	// Simulate a crash between Pod creation and the controller's state commit.
	if _, err = c.Executor.Ensure(root, task(), snapshot); err != nil {
		t.Fatal(err)
	}
	tick()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/ax/runtime/{id}/{operation}", c.RuntimeHTTP)
	api := httptest.NewTLSServer(mux)
	defer api.Close()
	run := func() *workload {
		t.Helper()
		current := task()
		token := filepath.Join(dir, "identity-"+current.InstanceID)
		if err = os.WriteFile(token, []byte(current.InstanceID), 0600); err != nil {
			t.Fatal(err)
		}
		w := &workload{client: api.Client(), endpoint: api.URL + "/v1/ax/runtime/" + id + "/", tokenFile: token, generation: strconv.Itoa(current.Generation)}
		rt := &taskRuntime{api: w, dir: dir}
		if err = w.call(root, "context", nil, &rt.runtimeContext); err != nil {
			t.Fatal(err)
		}
		sidecar := httptest.NewServer(sidecarHandler(w))
		defer sidecar.Close()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(root, &mcp.StreamableClientTransport{Endpoint: sidecar.URL}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		rt.tools = skills.TaskTools{Session: cs}
		if err = rt.run(root); err != nil {
			t.Fatal(err)
		}
		return w
	}
	old := run()
	waiting := task()
	if scenario == "missing_metrics" {
		if waiting.Phase != "closed" || waiting.Approval != nil || f.patches != 0 {
			t.Fatal("expected read-only diagnosis")
		}
		return
	}
	if waiting.Phase != "waiting_approval" || waiting.Approval == nil {
		t.Fatalf("expected approval, got phase %s checkpoint %s", waiting.Phase, waiting.Checkpoint)
	}
	var cp Checkpoint
	_ = json.Unmarshal(waiting.Checkpoint, &cp)
	if !slices.Contains(cp.Evidence.Gaps, "logs") {
		t.Fatal("missing degraded source")
	}
	if err = c.execute(root, waiting, snapshot, now); !errors.Is(err, ErrConflict) {
		t.Fatal("write before approval", err)
	}
	a := waiting.Approval
	if scenario == "denied" || scenario == "expired" {
		if scenario == "denied" {
			if err := c.Decide(root, id, a.ID, a.Digest, "sre", "denied", time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := c.Decide(root, id, a.ID, a.Digest, "sre", "approved", a.Expires.Add(time.Second)); err == nil {
				t.Fatal("accepted expired authorization")
			}
		}
		for range 3 {
			if err := c.reconcile(root, task(), a.Expires.Add(time.Second)); err != nil {
				t.Fatal(err)
			}
		}
		v := task()
		if v.Phase != "closed" || v.Approval.Decision != scenario || f.patches != 0 {
			t.Fatal("denied or expired plan executed", v.Phase, v.Approval.Decision)
		}
		return
	}
	for _, test := range []struct {
		actor, decision string
		want            bool
	}{{"stranger", "approved", false}, {"sre", "approved", true}, {"sre", "approved", true}, {"sre", "denied", false}} {
		err = c.Decide(root, id, a.ID, a.Digest, test.actor, test.decision, time.Now().UTC())
		if (err == nil) != test.want {
			t.Fatal(test, err)
		}
	}
	tick()
	tick()
	tick()
	if current := task(); current.Generation != 2 || current.Phase != "executing" {
		t.Fatal("resume", current.Phase, current.Generation)
	}
	if err = old.call(root, "execute", skills.TaskToolArgs{Digest: waiting.Digest}, nil); err == nil {
		t.Fatal("stale pod accepted")
	}
	if scenario == "target_changed" {
		f.Lock()
		f.image = "manual:v3"
		f.Unlock()
	}
	run()
	closed := task()
	if scenario == "target_changed" {
		if f.patches != 0 || closed.Outcome != "资源已变化，请重新评估" || closed.Phase != "closed" {
			t.Fatal("patch issued on drift", closed.Outcome)
		}
		return
	}
	if scenario == "low_traffic" {
		if f.patches != 1 || len(closed.Verification) != 3 || closed.Outcome != "未验证恢复，需要人工接手" {
			t.Fatal("invalid verification conclusion", closed.Outcome)
		}
		return
	}
	if closed.Phase != "closed" || closed.Outcome != "已验证恢复" || len(closed.Verification) != 2 || closed.Action != "confirmed" || closed.ReportDigest != Digest(closed.Report) {
		t.Fatalf("outcome %s %s action %s checks %v", closed.Phase, closed.Outcome, closed.Action, closed.Verification)
	}
	if f.pods != 2 || f.patches != 1 {
		t.Fatal(f.pods, f.patches)
	}
	if _, err = os.Stat(filepath.Join(dir, "report.md")); err != nil {
		t.Fatal(err)
	}
	tick()
	tick()
	if task().Sandbox != "awaiting_archive" {
		t.Fatal("unarchived PVC deleted")
	}
	for range 4 {
		d, err := store.ClaimDelivery(root, time.Now().Add(time.Second), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.FinishDelivery(root, d, time.Now(), true, "external-id"); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	tick()
	if task().Sandbox != "terminated" || len(f.resources) != 0 {
		t.Fatal("cleanup incomplete")
	}
}
