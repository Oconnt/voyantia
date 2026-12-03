package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Loki struct {
	endpoint string
	token    string
	tenant   string
	client   *http.Client
}

func NewLoki(baseURL, token, tenant string) (*Loki, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("LOKI_URL must be an HTTP(S) endpoint")
	}
	return &Loki{
		endpoint: strings.TrimRight(u.String(), "/") + "/loki/api/v1/query",
		token:    token, tenant: tenant,
		client: &http.Client{
			Timeout:       8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (l *Loki) ErrorCount(ctx context.Context, service string, at time.Time) (string, error) {
	if !serviceName.MatchString(service) {
		return "", fmt.Errorf("invalid Loki service")
	}
	query := fmt.Sprintf(`sum(count_over_time({service=%q} |~ "(?i)(error|exception|timeout|panic)" [15m]))`, service)
	params := url.Values{"query": {query}, "time": {at.Format(time.RFC3339Nano)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return "", err
	}
	if l.token != "" {
		req.Header.Set("Authorization", "Bearer "+l.token)
	}
	if l.tenant != "" {
		req.Header.Set("X-Scope-OrgID", l.tenant)
	}
	res, err := l.client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Loki HTTP %d", res.StatusCode)
	}
	var payload struct {
		Status string `json:"status"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Value []json.RawMessage `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	const bodyLimit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, bodyLimit+1))
	if err != nil {
		return "", err
	}
	if len(body) > bodyLimit {
		return "", fmt.Errorf("Loki response exceeds 1 MiB")
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", err
	}
	if payload.Status != "success" || payload.Data.ResultType != "vector" || payload.Data.Result == nil {
		return "", fmt.Errorf("unexpected Loki response")
	}
	if len(payload.Data.Result) == 0 {
		return "", nil
	}
	if len(payload.Data.Result) != 1 || len(payload.Data.Result[0].Value) != 2 {
		return "", fmt.Errorf("unexpected Loki sample")
	}
	var count string
	err = json.Unmarshal(payload.Data.Result[0].Value[1], &count)
	return count, err
}
