package gateway

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"voyantia/model"

	"voyantia/orchestration"
	"voyantia/orchestration/closedloop"
	"voyantia/skills"
)

func RunCLI() error {
	serve := flag.String("serve", "", "启动生产服务，指定服务目录 JSON")
	question := flag.String("ask", "", "交给 Agent 的排障问题")
	snapshot := flag.String("snapshot", "", "证据 JSON 文件，默认使用内置示例")
	evidence := flag.String("evidence", "", "离线查看指定服务的原始快照证据")
	minutes := flag.Int("minutes", 60, "离线证据时间窗口，单位分钟")
	runtime := flag.Bool("ax-runtime", false, "运行单任务工作流")
	sidecar := flag.Bool("ax-tools", false, "启动任务 MCP 服务")
	worker := flag.Bool("ax-worker", false, "运行 Docker 闭环任务")
	flag.Parse()
	if *runtime || *sidecar || *worker {
		if (*runtime && *sidecar) || flag.NFlag() != 1 || flag.NArg() != 0 {
			return fmt.Errorf("AX role must be specified alone")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if *worker {
			return closedloop.RunDockerWorkload(ctx)
		}
		if *sidecar {
			return closedloop.ServeTools(ctx)
		}
		return closedloop.RunWorkload(ctx)
	}

	if *serve != "" {
		if flag.NArg() != 0 || *question != "" || *evidence != "" || *snapshot != "" {
			return fmt.Errorf("-serve 不能与 CLI 排查模式同时使用")
		}
		cfg, err := LoadConfig(*serve)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return Serve(ctx, cfg, nil, slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	}

	if flag.NArg() != 0 || (strings.TrimSpace(*question) == "") == (*evidence == "") {
		flag.Usage()
		return fmt.Errorf("请指定 -ask 或 -evidence")
	}
	catalog, err := skills.Load(*snapshot)
	if err != nil {
		return err
	}
	if *evidence != "" {
		result, err := catalog.Evidence(*evidence, *minutes)
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}

	cfg, err := model.FromEnv()
	if err != nil {
		return err
	}
	tools, err := skills.CatalogTools(catalog)
	if err != nil {
		return err
	}
	if baseURL := os.Getenv("PROMETHEUS_URL"); baseURL != "" {
		if *snapshot == "" {
			return fmt.Errorf("使用 Prometheus 时请通过 -snapshot 提供对应环境的服务清单")
		}
		prometheus, err := skills.NewPrometheus(baseURL, os.Getenv("PROMETHEUS_TOKEN"))
		if err != nil {
			return err
		}
		metric, err := skills.PrometheusTool(catalog, prometheus)
		if err != nil {
			return err
		}
		tools = append(tools, metric)
	}
	if baseURL := os.Getenv("LOKI_URL"); baseURL != "" {
		if *snapshot == "" {
			return fmt.Errorf("使用 Loki 时请通过 -snapshot 提供对应环境的服务清单")
		}
		loki, err := skills.NewLoki(baseURL, os.Getenv("LOKI_TOKEN"), os.Getenv("LOKI_TENANT"))
		if err != nil {
			return err
		}
		logs, err := skills.LokiTool(catalog, loki)
		if err != nil {
			return err
		}
		tools = append(tools, logs)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	llm, err := model.New(ctx, cfg)
	if err != nil {
		return fmt.Errorf("初始化模型: %w", err)
	}
	onCall, err := orchestration.NewAgent(orchestration.DefaultOnCallConfig(llm, tools...))
	if err != nil {
		return err
	}
	report, err := orchestration.GenerateReport(ctx, onCall, *question, 10)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, report)
	return err
}
