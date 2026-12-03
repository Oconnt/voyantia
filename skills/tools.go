package skills

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

type evidenceArgs struct {
	Service string `json:"service" jsonschema:"服务清单中的服务名"`
	Minutes int    `json:"minutes" jsonschema:"快照结束前的分钟数，1 到 1440"`
}

type metricArgs struct {
	Service string `json:"service" jsonschema:"服务清单中的服务名"`
	Kind    string `json:"kind" jsonschema:"request_rate、error_ratio、p95_latency_seconds 三者之一"`
}

type toolResult[T any] struct {
	Data  *T     `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

func result[T any](data T, err error) toolResult[T] {
	if err != nil {
		return toolResult[T]{Error: err.Error()}
	}
	return toolResult[T]{Data: &data}
}

func CatalogTools(catalog *Catalog) ([]tool.Tool, error) {
	list, err := functiontool.New(functiontool.Config{
		Name: "list_services", Description: "查看服务清单、快照来源和截止时间。",
	}, func(_ agent.Context, _ struct{}) (map[string]any, error) {
		return map[string]any{"services": catalog.Names(), "source": catalog.Source, "as_of": catalog.AsOf}, nil
	})
	if err != nil {
		return nil, err
	}
	evidence, err := functiontool.New(functiontool.Config{
		Name: "get_incident_evidence", Description: "读取指定服务的告警、日志摘要、发布记录、指标快照和排障手册。",
	}, func(_ agent.Context, args evidenceArgs) (toolResult[Evidence], error) {
		data, err := catalog.Evidence(args.Service, args.Minutes)
		return result(data, err), nil
	})
	if err != nil {
		return nil, err
	}
	return []tool.Tool{list, evidence}, nil
}

func PrometheusTool(catalog *Catalog, prometheus *Prometheus) (tool.Tool, error) {
	return Skill[metricArgs, toolResult[Metric]]{
		Name: "get_current_metric", Description: "从 Prometheus 查询最近 5 分钟聚合的请求速率、5xx 比例或 P95 延迟。",
		Run: func(ctx context.Context, args metricArgs) (toolResult[Metric], error) {
			if _, ok := catalog.Services[args.Service]; !ok {
				return result(Metric{}, fmt.Errorf("未知服务 %q", args.Service)), nil
			}
			data, err := prometheus.Query(ctx, args.Service, args.Kind)
			return result(data, err), nil
		}}.ToTool()
}

func LokiTool(catalog *Catalog, loki *Loki) (tool.Tool, error) {
	type args struct {
		Service string `json:"service"`
	}
	type reading struct {
		At    time.Time `json:"at"`
		Count string    `json:"count"`
	}
	return functiontool.New(functiontool.Config{Name: "get_log_error_count", Description: "查询 Loki 最近 15 分钟匹配错误关键词的日志条数，空值表示缺少样本。"}, func(ctx agent.Context, a args) (toolResult[reading], error) {
		if _, ok := catalog.Services[a.Service]; !ok {
			return result(reading{}, fmt.Errorf("未知服务 %q", a.Service)), nil
		}
		at := time.Now().UTC()
		count, err := loki.ErrorCount(ctx, a.Service, at)
		return result(reading{at, count}, err), nil
	})
}
