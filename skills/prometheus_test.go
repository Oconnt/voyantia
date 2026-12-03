package skills

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPrometheusQuery(t *testing.T) {
	prom, err := NewPrometheus("https://prometheus.example.com", "example")
	if err != nil {
		t.Fatal(err)
	}
	prom.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/query" || r.Header.Get("Authorization") != "Bearer example" ||
			!strings.Contains(r.URL.Query().Get("query"), `service="checkout"`) || r.URL.Query().Get("time") == "" {
			t.Fatalf("意外的 Prometheus 请求: %s %s", r.Method, r.URL)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[123,"0.08"]}]}}`)),
		}, nil
	})

	got, err := prom.Query(t.Context(), "checkout", "error_ratio")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Samples) != 1 || got.Samples[0].Value != "0.08" || got.Samples[0].UnixSeconds != 123 {
		t.Fatalf("意外的指标结果: %+v", got)
	}
	if _, err := prom.Query(t.Context(), `checkout"}`, "error_ratio"); err == nil {
		t.Fatal("应拒绝无效服务名")
	}
}
