package skills

type Runbook struct {
	Owner           string            `json:"owner"`
	Runbook         string            `json:"runbook"`
	Checks          []string          `json:"checks"`
	PrometheusRules map[string]string `json:"prometheus_rules,omitempty"`
}
