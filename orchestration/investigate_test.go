package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"voyantia/skills"
	"voyantia/state"
)

type mockTelemetry struct{}

func (mockTelemetry) QueryAt(_ context.Context, service, kind string, _ time.Time) (skills.Metric, error) {
	if service != "checkout" {
		return skills.Metric{}, fmt.Errorf("unexpected service")
	}
	switch kind {
	case "request_rate":
		return skills.Metric{Samples: []skills.Sample{{Value: "100"}}}, nil
	case "error_ratio":
		return skills.Metric{Samples: []skills.Sample{{Value: "NaN"}}}, nil
	default:
		return skills.Metric{}, fmt.Errorf("upstream down")
	}
}

func (mockTelemetry) QueryRuleAt(_ context.Context, service, rule string, _ time.Time) (skills.Metric, error) {
	if service != "checkout" || rule != "service:p95" {
		return skills.Metric{}, fmt.Errorf("unexpected recording rule")
	}
	return skills.Metric{Samples: []skills.Sample{{Value: "0.7"}}}, nil
}

type stubModel func(*model.LLMRequest) (*model.LLMResponse, error)

func (stubModel) Name() string { return "stub" }

func (f stubModel) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) { yield(f(req)) }
}

const stubReport = `{"summary":"告警已触发","impact":"未知","facts":[{"text":"当时请求率为 100","evidence_ids":["onset:request_rate"]}],"hypotheses":[],"actions":["人工验证连接池"],"gaps":["缺少可用的 5xx 比例"]}`

func TestInvestigatorCollectsEvidenceAndValidatesCitations(t *testing.T) {
	ctx := t.Context()
	store, err := state.OpenStore(ctx, filepath.Join(t.TempDir(), "incident.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := SREConfig{
		Services: map[string]skills.Runbook{
			"checkout": {Owner: "sre", PrometheusRules: map[string]string{"p95_latency_seconds": "service:p95"}},
		},
		PrometheusURL: "https://prometheus.example.com",
	}
	at := time.Now().Add(-20 * time.Minute).UTC()
	if _, err := store.RecordChange(ctx, state.Change{ID: "deploy-1", Service: "checkout", At: at.Add(-time.Minute), Summary: "v2 deployed"}); err != nil {
		t.Fatal(err)
	}
	llm := stubModel(func(req *model.LLMRequest) (*model.LLMResponse, error) {
		if req.Config.ResponseSchema == nil || req.Config.ResponseMIMEType != "application/json" {
			return nil, fmt.Errorf("missing structured output configuration")
		}
		var p Packet
		if err := json.Unmarshal([]byte(req.Contents[len(req.Contents)-1].Parts[0].Text), &p); err != nil {
			return nil, err
		}
		if p.Skill.Owner != "sre" || len(p.Changes) != 1 || len(p.Readings) != 9 ||
			p.Readings[1].Status != "invalid" || p.Readings[2].Window != "recording_rule" || p.Readings[2].Value == nil ||
			p.LokiStatus != "disabled" {
			return nil, fmt.Errorf("unexpected evidence packet: %+v", p)
		}
		return &model.LLMResponse{Content: genai.NewContentFromText(stubReport, genai.RoleModel)}, nil
	})
	investigator, err := NewSREAgent(llm, cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	investigator.prometheus = mockTelemetry{}
	evidence, report, err := investigator.Investigate(ctx, state.Alert{ID: "incident", Service: "checkout", Name: "HighErrorRate", StartedAt: at, Status: "firing"})
	if err != nil {
		t.Fatal(err)
	}
	var packet Packet
	if err := json.Unmarshal(evidence, &packet); err != nil {
		t.Fatal(err)
	}
	if report == "" || packet.Readings[0].ID != "before:request_rate" || !packet.Readings[0].At.Equal(at.Add(-5*time.Minute)) {
		t.Fatalf("unexpected evidence or report: %s %s", evidence, report)
	}
	if _, err := validateReport(stubReport, Packet{}); err == nil {
		t.Fatal("report with fabricated citation was accepted")
	}
}
