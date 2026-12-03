package skills

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"time"
)

var serviceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

type Observation struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"`
	Summary string    `json:"summary"`
}

type Service struct {
	Runbook      string        `json:"runbook"`
	Observations []Observation `json:"observations"`
}

type Catalog struct {
	Source   string             `json:"source"`
	AsOf     time.Time          `json:"as_of"`
	Services map[string]Service `json:"services"`
}

//go:embed example/incident.json
var demo []byte

func Load(path string) (*Catalog, error) {
	if path == "" {
		return parseCatalog(demo)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseCatalog(data)
}

func parseCatalog(data []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("解析证据快照: %w", err)
	}
	if c.AsOf.IsZero() || c.Source == "" || len(c.Services) == 0 {
		return nil, fmt.Errorf("证据快照需要 source、as_of 和至少一个服务")
	}
	for name, svc := range c.Services {
		if !serviceName.MatchString(name) {
			return nil, fmt.Errorf("无效服务名 %q", name)
		}
		for _, obs := range svc.Observations {
			switch obs.Kind {
			case "alert", "log", "change", "metric":
			default:
				return nil, fmt.Errorf("服务 %q 的证据类型无效: %q", name, obs.Kind)
			}
			if obs.Time.IsZero() || obs.Time.After(c.AsOf) || obs.Summary == "" {
				return nil, fmt.Errorf("服务 %q 的证据时间或摘要无效", name)
			}
		}
	}
	return &c, nil
}

func (c *Catalog) Names() []string {
	names := make([]string, 0, len(c.Services))
	for name := range c.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type Evidence struct {
	Service      string        `json:"service"`
	Source       string        `json:"source"`
	From         time.Time     `json:"from"`
	To           time.Time     `json:"to"`
	Runbook      string        `json:"runbook,omitempty"`
	Observations []Observation `json:"observations"`
	Truncated    bool          `json:"truncated"`
}

func (c *Catalog) Evidence(name string, minutes int) (Evidence, error) {
	svc, ok := c.Services[name]
	if !ok {
		return Evidence{}, fmt.Errorf("未知服务 %q，请先查看服务清单", name)
	}
	if minutes < 1 || minutes > 1440 {
		return Evidence{}, fmt.Errorf("时间窗口必须在 1 到 1440 分钟之间")
	}
	result := Evidence{
		Service:      name,
		Source:       c.Source,
		From:         c.AsOf.Add(-time.Duration(minutes) * time.Minute),
		To:           c.AsOf,
		Runbook:      svc.Runbook,
		Observations: make([]Observation, 0),
	}
	for _, obs := range svc.Observations {
		if !obs.Time.Before(result.From) {
			result.Observations = append(result.Observations, obs)
		}
	}
	sort.SliceStable(result.Observations, func(i, j int) bool {
		return result.Observations[i].Time.Before(result.Observations[j].Time)
	})
	const limit = 50
	if len(result.Observations) > limit {
		result.Observations = result.Observations[len(result.Observations)-limit:]
		result.Truncated = true
	}
	return result, nil
}
