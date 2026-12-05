package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"voyantia/model"
	"voyantia/orchestration/closedloop"
	"voyantia/orchestration/workflow"
	"voyantia/skills"
)

type Config struct {
	A2APeers        map[string]workflow.Peer
	SkillsMPKey     string
	AX              *closedloop.Config
	AdminToken      string
	ControlFile     string
	OAuth           OAuthConfig
	Backend         string
	Address         string
	Database        string
	Services        map[string]skills.Runbook
	WebhookToken    string
	OperatorToken   string
	ChangeToken     string
	MetricsToken    string
	PrometheusURL   string
	PrometheusToken string
	LokiURL         string
	LokiToken       string
	LokiTenant      string
	Model           model.Config
	Workers         int
	Capacity        int
	Retention       time.Duration
}

func LoadConfig(path string) (Config, error) {
	cfg := Config{AdminToken: os.Getenv("AIOPS_ADMIN_TOKEN"), ControlFile: envDefault("AIOPS_CONTROL_FILE", "voyantia-control.json"), OAuth: OAuthConfig{Endpoint: os.Getenv("AIOPS_OAUTH_INTROSPECTION_URL"), ClientID: os.Getenv("AIOPS_OAUTH_CLIENT_ID"), ClientSecret: os.Getenv("AIOPS_OAUTH_CLIENT_SECRET"), Audience: os.Getenv("AIOPS_OAUTH_AUDIENCE")}, Backend: envDefault("AIOPS_STORAGE_BACKEND", "sqlite"),
		SkillsMPKey:     os.Getenv("SKILLSMP_API_KEY"),
		Address:         envDefault("AIOPS_ADDR", "127.0.0.1:8080"),
		Database:        envDefault("AIOPS_DB", "voyantia.db"),
		WebhookToken:    os.Getenv("AIOPS_WEBHOOK_TOKEN"),
		OperatorToken:   os.Getenv("AIOPS_OPERATOR_TOKEN"),
		ChangeToken:     os.Getenv("AIOPS_CHANGE_TOKEN"),
		MetricsToken:    os.Getenv("AIOPS_METRICS_TOKEN"),
		PrometheusURL:   os.Getenv("PROMETHEUS_URL"),
		PrometheusToken: os.Getenv("PROMETHEUS_TOKEN"),
		LokiURL:         os.Getenv("LOKI_URL"), LokiToken: os.Getenv("LOKI_TOKEN"), LokiTenant: os.Getenv("LOKI_TENANT"),
	}
	var err error
	cfg.A2APeers, err = workflow.ParsePeers(os.Getenv("AIOPS_A2A_PEERS"), os.Getenv)
	if err != nil {
		return Config{}, err
	}
	if path := os.Getenv("AIOPS_AX_CONFIG"); path != "" {
		cfg.AX, err = closedloop.LoadConfig(path)
		if err != nil {
			return Config{}, err
		}
	}
	cfg.Model, err = model.FromEnv()
	if err != nil && !errors.Is(err, model.ErrMissingAPIKey) {
		return Config{}, err
	}

	if cfg.OAuth != (OAuthConfig{}) {
		if err := cfg.OAuth.validate(); err != nil {
			return Config{}, err
		}
	} else {
		tokens := map[string]string{
			"AIOPS_WEBHOOK_TOKEN": cfg.WebhookToken, "AIOPS_OPERATOR_TOKEN": cfg.OperatorToken,
			"AIOPS_CHANGE_TOKEN": cfg.ChangeToken, "AIOPS_METRICS_TOKEN": cfg.MetricsToken,
		}
		if cfg.AdminToken != "" {
			tokens["AIOPS_ADMIN_TOKEN"] = cfg.AdminToken
		}
		seen := make(map[string]bool, len(tokens))
		for name, token := range tokens {
			if len(token) < 32 || strings.ContainsAny(token, " \r\n\t") {
				return Config{}, fmt.Errorf("%s must have at least 32 non-whitespace bytes", name)
			}
			if seen[token] {
				return Config{}, fmt.Errorf("gateway tokens must be distinct")
			}
			seen[token] = true
		}
	}
	if cfg.Workers, err = boundedEnv("AIOPS_WORKERS", 2, 1, 16); err != nil {
		return Config{}, err
	}
	if cfg.Capacity, err = boundedEnv("AIOPS_QUEUE_CAPACITY", 1000, 100, 10000); err != nil {
		return Config{}, err
	}
	days, err := boundedEnv("AIOPS_RETENTION_DAYS", 30, 1, 365)
	if err != nil {
		return Config{}, err
	}
	cfg.Retention = time.Duration(days) * 24 * time.Hour
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, bodyLimit+1))
	if err != nil {
		return Config{}, err
	}
	if len(data) > bodyLimit {
		return Config{}, fmt.Errorf("service config exceeds 1 MiB")
	}
	var catalog struct {
		Services map[string]skills.Runbook `json:"services"`
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&catalog); err != nil {
		return Config{}, fmt.Errorf("decode service config: %w", err)
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF || len(catalog.Services) == 0 {
		return Config{}, fmt.Errorf("service config must contain one object with configured services")
	}
	if err := validateSkills(catalog.Services); err != nil {
		return Config{}, err
	}
	cfg.Services = catalog.Services
	return cfg, nil
}

func envDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func boundedEnv(key string, fallback, min, max int) (int, error) {
	n, err := strconv.Atoi(envDefault(key, strconv.Itoa(fallback)))
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s must be in %d..%d", key, min, max)
	}
	return n, nil
}

func validateSkills(services map[string]skills.Runbook) error {
	for service, skill := range services {
		if !servicePattern.MatchString(service) || strings.TrimSpace(skill.Owner) == "" || len(skill.Owner) > 100 ||
			strings.TrimSpace(skill.Runbook) == "" || len(skill.Runbook) > 500 || len(skill.Checks) == 0 || len(skill.Checks) > 10 {
			return fmt.Errorf("invalid service skill for %q", service)
		}
		for kind, rule := range skill.PrometheusRules {
			if (kind != "request_rate" && kind != "error_ratio" && kind != "p95_latency_seconds") || !skills.ValidRecordingRule(rule) {
				return fmt.Errorf("invalid recording rule for %q/%q", service, kind)
			}
		}
		for _, check := range skill.Checks {
			if strings.TrimSpace(check) == "" || len(check) > 500 {
				return fmt.Errorf("invalid check in service skill for %q", service)
			}
		}
	}
	return nil
}
