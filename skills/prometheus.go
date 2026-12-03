package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type Prometheus struct {
	endpoint string
	token    string
	client   *http.Client
}

func NewPrometheus(baseURL, token string) (*Prometheus, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("PROMETHEUS_URL 必须是有效 HTTP(S) 地址")
	}
	return &Prometheus{
		endpoint: strings.TrimRight(u.String(), "/") + "/api/v1/query",
		token:    token,
		client: &http.Client{
			Timeout:       8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

type Metric struct {
	Source   string    `json:"source"`
	Query    string    `json:"query"`
	At       time.Time `json:"at"`
	Samples  []Sample  `json:"samples"`
	Warnings []string  `json:"warnings,omitempty"`
}

type Sample struct {
	Labels      map[string]string `json:"labels"`
	UnixSeconds float64           `json:"unix_seconds"`
	Value       string            `json:"value"`
}

func (p *Prometheus) Query(ctx context.Context, service, kind string) (Metric, error) {
	return p.QueryAt(ctx, service, kind, time.Now().UTC())
}

func (p *Prometheus) QueryAt(ctx context.Context, service, kind string, at time.Time) (Metric, error) {
	if !serviceName.MatchString(service) {
		return Metric{}, fmt.Errorf("无效服务名")
	}
	var query string
	switch kind {
	case "request_rate":
		query = fmt.Sprintf(`sum(rate(http_requests_total{service=%q}[5m]))`, service)
	case "error_ratio":
		query = fmt.Sprintf(`(sum(rate(http_requests_total{service=%q,status=~"5[0-9]{2}"}[5m])) or 0 * sum(rate(http_requests_total{service=%q}[5m]))) / sum(rate(http_requests_total{service=%q}[5m]))`, service, service, service)
	case "p95_latency_seconds":
		query = fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (rate(http_request_duration_seconds_bucket{service=%q}[5m])))`, service)
	default:
		return Metric{}, fmt.Errorf("未知指标 %q", kind)
	}

	return p.instant(ctx, query, at)
}

var recordingRule = regexp.MustCompile(`^[A-Za-z_:][A-Za-z0-9_:]{0,127}$`)

func ValidRecordingRule(name string) bool { return recordingRule.MatchString(name) }

func (p *Prometheus) QueryRuleAt(ctx context.Context, service, rule string, at time.Time) (Metric, error) {
	if !serviceName.MatchString(service) || !ValidRecordingRule(rule) {
		return Metric{}, fmt.Errorf("无效服务名或记录规则名称")
	}
	return p.instant(ctx, fmt.Sprintf(`%s{service=%q}`, rule, service), at)
}

func (p *Prometheus) instant(ctx context.Context, query string, at time.Time) (Metric, error) {
	params := url.Values{"query": {query}, "time": {at.Format(time.RFC3339Nano)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return Metric{}, err
	}
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return Metric{}, fmt.Errorf("Prometheus 请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Metric{}, fmt.Errorf("Prometheus 返回 HTTP %d", resp.StatusCode)
	}

	var payload struct {
		Status   string   `json:"status"`
		Warnings []string `json:"warnings"`
		Data     struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Labels map[string]string `json:"metric"`
				Value  []json.RawMessage `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	const maxBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return Metric{}, fmt.Errorf("读取 Prometheus 响应: %w", err)
	}
	if len(body) > maxBody {
		return Metric{}, fmt.Errorf("Prometheus 响应超过 1 MiB")
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return Metric{}, fmt.Errorf("解析 Prometheus 响应: %w", err)
	}
	if payload.Status != "success" || payload.Data.ResultType != "vector" || payload.Data.Result == nil {
		return Metric{}, fmt.Errorf("Prometheus 响应缺少有效的即时向量")
	}
	samples := make([]Sample, 0, len(payload.Data.Result))
	for _, item := range payload.Data.Result {
		sample := Sample{Labels: item.Labels}
		if len(item.Value) != 2 ||
			json.Unmarshal(item.Value[0], &sample.UnixSeconds) != nil ||
			json.Unmarshal(item.Value[1], &sample.Value) != nil || sample.Value == "" {
			return Metric{}, fmt.Errorf("Prometheus 返回无效样本")
		}
		samples = append(samples, sample)
	}
	return Metric{Source: "Prometheus", Query: query, At: at, Samples: samples, Warnings: payload.Warnings}, nil
}
