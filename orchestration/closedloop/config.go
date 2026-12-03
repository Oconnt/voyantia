// Package closedloop coordinates durable, tenant-scoped tasks and their isolated Kubernetes runtimes.
package closedloop

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"voyantia/skills"
)

type Config struct {
	DashboardURL     string             `json:"dashboard_url,omitempty"`
	ControlNamespace string             `json:"control_namespace"`
	RetainWorkspace  bool               `json:"retain_workspace"`
	ModelHosts       []string           `json:"model_hosts"`
	Tenant           string             `json:"tenant"`
	Namespace        string             `json:"namespace"`
	Image            string             `json:"image"`
	API              string             `json:"control_url"`
	CAConfigMap      string             `json:"ca_config_map"`
	StorageClass     string             `json:"storage_class"`
	MaxPods          int                `json:"max_pods"`
	TimeoutMinutes   int                `json:"timeout_minutes"`
	Approvers        []string           `json:"approvers"`
	ApprovalKeyEnv   string             `json:"approval_key_env"`
	Rules            map[string]Rule    `json:"rules"`
	Channels         map[string]Channel `json:"channels"`
}
type Channel struct {
	Driver     string `json:"driver,omitempty"`
	Target     string `json:"target,omitempty"`
	AppID      string `json:"app_id,omitempty"`
	TenantKey  string `json:"tenant_key,omitempty"`
	VerifyEnv  string `json:"verification_token_env,omitempty"`
	EncryptEnv string `json:"encrypt_key_env,omitempty"`
	IssueType  string `json:"issue_type,omitempty"`
	User       string `json:"user,omitempty"`
	URL        string `json:"url"`
	TokenEnv   string `json:"token_env"`
}
type Rule struct {
	Namespace       string  `json:"namespace"`
	Deployment      string  `json:"deployment"`
	Container       string  `json:"container"`
	RestoreImage    string  `json:"restore_image"`
	MinRate         float64 `json:"min_request_rate"`
	MaxError        float64 `json:"max_error_ratio"`
	IntervalSeconds int     `json:"interval_seconds"`
	Windows         int     `json:"healthy_windows"`
	MaxRounds       int     `json:"max_rounds"`
	ApprovalMinutes int     `json:"approval_minutes"`
}
type Snapshot struct {
	Destinations   map[string]string `json:"destinations,omitempty"`
	ModelBaseURL   string            `json:"model_base_url,omitempty"`
	ModelProfileID string            `json:"model_profile_id,omitempty"`
	Service        string            `json:"service"`
	Image          string            `json:"image"`
	Model          string            `json:"model"`
	Provider       string            `json:"provider"`
	ModelVersion   string            `json:"model_version"`
	Revision       uint64            `json:"config_revision"`
	Skills         map[string]string `json:"skills"`
	Runbook        skills.Runbook    `json:"runbook"`
	Rule           Rule              `json:"policy"`
	Channels       []string          `json:"channels"`
}

var dns = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
var imageDigest = regexp.MustCompile(`^[a-zA-Z0-9._:/-]+@sha256:[0-9a-f]{64}$`)
var envName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("invalid AX configuration")
	}
	if !dns.MatchString(cfg.ControlNamespace) || !dns.MatchString(cfg.Namespace) || !dns.MatchString(cfg.Tenant) || !dns.MatchString(cfg.CAConfigMap) || !imageDigest.MatchString(cfg.Image) || !httpsEndpoint(cfg.API) {
		return nil, fmt.Errorf("AX requires a tenant, namespace, CA ConfigMap, digest-pinned image and HTTPS control_url")
	}
	if cfg.DashboardURL != "" && !httpsEndpoint(cfg.DashboardURL) {
		return nil, fmt.Errorf("dashboard_url requires HTTPS")
	}
	if len(cfg.ModelHosts) == 0 {
		return nil, fmt.Errorf("configure at least one model authority in model_hosts")
	}
	for _, host := range cfg.ModelHosts {
		u, err := url.Parse("https://" + host)
		if err != nil || host == "" || u.Host != host || u.Hostname() == "" || u.User != nil {
			return nil, fmt.Errorf("invalid model authority")
		}
	}
	cfg.API = strings.TrimRight(cfg.API, "/")
	if cfg.MaxPods < 1 || cfg.MaxPods > 100 || cfg.TimeoutMinutes < 1 || cfg.TimeoutMinutes > 10080 {
		return nil, fmt.Errorf("AX max_pods must be 1..100 and timeout_minutes 1..10080")
	}
	for name, ch := range cfg.Channels {
		if err := ch.validate(name); err != nil {
			return nil, err
		}
		switch name {
		case "approval", "im", "jira", "confluence":
		default:
			return nil, fmt.Errorf("unknown delivery channel %q", name)
		}
		if !httpsEndpoint(ch.URL) || !envName.MatchString(ch.TokenEnv) || os.Getenv(ch.TokenEnv) == "" {
			return nil, fmt.Errorf("invalid AX channel %s or missing connector credential", name)
		}
	}
	for service, r := range cfg.Rules {
		if !dns.MatchString(r.Namespace) || !dns.MatchString(r.Deployment) || !dns.MatchString(r.Container) {
			return nil, fmt.Errorf("invalid Kubernetes target for %s", service)
		}
		if r.RestoreImage == "" {
			continue
		}
		if !imageDigest.MatchString(r.RestoreImage) || r.MinRate <= 0 || r.MaxError <= 0 || r.MaxError >= 1 || r.IntervalSeconds < 1 || r.IntervalSeconds > 86400 || r.Windows < 1 || r.MaxRounds < r.Windows || r.MaxRounds > 200 || r.ApprovalMinutes < 1 || r.ApprovalMinutes > 10080 || len(cfg.Approvers) == 0 || (cfg.Channels["approval"].Driver != "feishu" && (!envName.MatchString(cfg.ApprovalKeyEnv) || len(os.Getenv(cfg.ApprovalKeyEnv)) < 32)) || cfg.Channels["approval"].URL == "" {
			return nil, fmt.Errorf("invalid remediation/approval policy for %s", service)
		}
	}
	return &cfg, nil
}
func httpsEndpoint(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}
func (c Config) Deadline(now time.Time) time.Time {
	return now.Add(time.Duration(c.TimeoutMinutes) * time.Minute)
}

func (ch Channel) validate(name string) error {
	switch ch.Driver {
	case "", "adapter":
		return nil
	case "feishu":
		if (name == "approval" || name == "im") && ch.Target != "" && ch.AppID != "" && (name != "approval" || (ch.TenantKey != "" && os.Getenv(ch.VerifyEnv) != "" && os.Getenv(ch.EncryptEnv) != "")) {
			return nil
		}
	case "jira":
		if name == "jira" && regexp.MustCompile("^[A-Z][A-Z0-9_]*$").MatchString(ch.Target) && ch.IssueType != "" {
			return nil
		}
	case "confluence":
		if name == "confluence" && regexp.MustCompile("^[0-9]+$").MatchString(ch.Target) {
			return nil
		}
	}
	return fmt.Errorf("invalid %s connector configuration", name)
}

func (c Config) DestinationVersions() map[string]string {
	out := map[string]string{}
	for id, ch := range c.Channels {
		b, _ := json.Marshal(ch)
		out[id] = Digest(b)
	}
	return out
}
