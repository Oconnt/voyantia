// Package closedloop coordinates durable, tenant-scoped tasks and their execution backends.
package closedloop

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"voyantia/skills"
)

type KubeConnection struct {
	URL       string `json:"url"`
	CAFile    string `json:"ca_file"`
	TokenFile string `json:"token_file"`
}
type Config struct {
	KubeConnection   *KubeConnection    `json:"kubernetes_api,omitempty"`
	Backend          string             `json:"backend,omitempty"`
	WorkspaceDir     string             `json:"workspace_dir,omitempty"`
	DockerSocket     string             `json:"docker_socket,omitempty"`
	DockerNetwork    string             `json:"docker_network,omitempty"`
	RuntimeCA        string             `json:"runtime_ca_file,omitempty"`
	TLSCert          string             `json:"tls_cert_file,omitempty"`
	TLSKey           string             `json:"tls_key_file,omitempty"`
	MaxConcurrent    int                `json:"max_concurrent,omitempty"`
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
	TargetDriver    string  `json:"target_driver,omitempty"`
	TargetURL       string  `json:"target_url,omitempty"`
	TargetTokenEnv  string  `json:"target_token_env,omitempty"`
}
type Snapshot struct {
	Backend         string            `json:"backend,omitempty"`
	BackendLocation string            `json:"backend_location,omitempty"`
	Destinations    map[string]string `json:"destinations,omitempty"`
	ModelBaseURL    string            `json:"model_base_url,omitempty"`
	ModelProfileID  string            `json:"model_profile_id,omitempty"`
	Service         string            `json:"service"`
	Image           string            `json:"image"`
	Model           string            `json:"model"`
	Provider        string            `json:"provider"`
	ModelVersion    string            `json:"model_version"`
	Revision        uint64            `json:"config_revision"`
	Skills          map[string]string `json:"skills"`
	Runbook         skills.Runbook    `json:"runbook"`
	Rule            Rule              `json:"policy"`
	Channels        []string          `json:"channels"`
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
	cfg.Backend = backendName(cfg.Backend)
	if k := cfg.KubeConnection; k != nil && (!httpsEndpoint(k.URL) || !filepath.IsAbs(k.CAFile) || !filepath.IsAbs(k.TokenFile)) {
		return nil, fmt.Errorf("invalid kubernetes_api TLS endpoint or credential file paths")
	}
	if !dns.MatchString(cfg.Tenant) {
		return nil, fmt.Errorf("invalid AX tenant")
	}
	if cfg.MaxConcurrent != 0 && cfg.MaxPods != 0 && cfg.MaxPods != cfg.MaxConcurrent {
		return nil, fmt.Errorf("max_concurrent conflicts with max_pods")
	}
	cfg.MaxConcurrent = cfg.concurrency()
	switch cfg.Backend {
	case "k8s":
		if !dns.MatchString(cfg.ControlNamespace) || !dns.MatchString(cfg.Namespace) || !dns.MatchString(cfg.CAConfigMap) || !imageDigest.MatchString(cfg.Image) || !httpsEndpoint(cfg.API) {
			return nil, fmt.Errorf("k8s requires namespaces, CA ConfigMap, digest-pinned image and HTTPS control_url")
		}
		if cfg.TLSCert == "" && cfg.TLSKey == "" {
			cfg.TLSCert = "/var/run/ax-tls/tls.crt"
			cfg.TLSKey = "/var/run/ax-tls/tls.key"
		}
	case "local":
		if cfg.WorkspaceDir == "" {
			return nil, fmt.Errorf("local backend requires workspace_dir")
		}
		if !filepath.IsAbs(cfg.WorkspaceDir) {
			cfg.WorkspaceDir = filepath.Join(filepath.Dir(path), cfg.WorkspaceDir)
		}
		cfg.WorkspaceDir, err = filepath.Abs(cfg.WorkspaceDir)
		if err != nil {
			return nil, err
		}
		if cfg.API != "" && !safeEndpoint(cfg.API) {
			return nil, fmt.Errorf("local control_url must use HTTPS or loopback HTTP")
		}
	case "docker":
		if !httpsEndpoint(cfg.API) || cfg.DockerNetwork == "" || !(imageDigest.MatchString(cfg.Image) || dockerImageID.MatchString(cfg.Image)) {
			return nil, fmt.Errorf("docker requires HTTPS control_url, an internal docker_network and an immutable image")
		}
		if cfg.DockerSocket == "" {
			cfg.DockerSocket = "/var/run/docker.sock"
		}
		if !filepath.IsAbs(cfg.DockerSocket) {
			return nil, fmt.Errorf("docker_socket must be absolute")
		}
	default:
		return nil, fmt.Errorf("unknown AX backend %q", cfg.Backend)
	}
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return nil, fmt.Errorf("configure both tls_cert_file and tls_key_file")
	}
	if ch, ok := cfg.Channels["approval"]; ok && ch.Driver != "feishu" && cfg.API == "" && cfg.DashboardURL == "" {
		return nil, fmt.Errorf("approval adapter requires dashboard_url or control_url")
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
	if cfg.MaxConcurrent < 1 || cfg.MaxConcurrent > 100 || cfg.TimeoutMinutes < 1 || cfg.TimeoutMinutes > 10080 {
		return nil, fmt.Errorf("AX concurrency must be 1..100 and timeout_minutes 1..10080")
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
		if r.TargetDriver == "http" {
			if !safeEndpoint(r.TargetURL) || !dns.MatchString(r.Deployment) || !envName.MatchString(r.TargetTokenEnv) || os.Getenv(r.TargetTokenEnv) == "" {
				return nil, fmt.Errorf("invalid HTTP release target or missing credential for %s", service)
			}
		} else if r.TargetURL != "" || r.TargetTokenEnv != "" || (r.TargetDriver != "" && r.TargetDriver != "k8s") || !dns.MatchString(r.Namespace) || !dns.MatchString(r.Deployment) || !dns.MatchString(r.Container) {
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
func (c Config) concurrency() int {
	if c.MaxConcurrent != 0 {
		return c.MaxConcurrent
	}
	return c.MaxPods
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

var dockerImageID = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

func backendName(s string) string {
	if s == "" || s == "kubernetes" {
		return "k8s"
	}
	return s
}
func safeEndpoint(s string) bool {
	if httpsEndpoint(s) {
		return true
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return net.ParseIP(u.Hostname()).IsLoopback()
}
func (c Config) Location() string {
	switch backendName(c.Backend) {
	case "local":
		return c.WorkspaceDir
	case "docker":
		return c.DockerSocket + "|" + c.DockerNetwork
	default:
		if c.KubeConnection != nil {
			return strings.TrimRight(c.KubeConnection.URL, "/") + "|" + c.Namespace
		}
		return c.Namespace
	}
}

// Allow plaintext observability only on the controller's numeric loopback address.
func (c Config) AllowsObservability(s string) bool {
	return httpsEndpoint(s) || (backendName(c.Backend) != "k8s" && safeEndpoint(s))
}
