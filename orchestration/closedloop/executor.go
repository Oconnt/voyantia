package closedloop

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"voyantia/state"
)

var taskIDPattern = regexp.MustCompile("^[0-9a-f]{64}$")

// Ready denotes an instance that can accept its first task-scoped callback.
// Inspect returns a zero Instance for an absent generation; transport errors are distinct.
type Instance struct {
	ID            string
	Ready, Exited bool
}
type Executor interface {
	Ensure(context.Context, state.Task, Snapshot) (Instance, error)
	Inspect(context.Context, state.Task) (Instance, error)
	Stop(context.Context, state.Task) (bool, error)
	Release(context.Context, state.Task) (bool, error)
	Authenticate(context.Context, state.Task, string) bool
	Close() error
}
type ReleaseTarget interface {
	Observe(context.Context, Rule) (Deployment, error)
	Restore(context.Context, Rule, Deployment, string) error
}

func (c *Control) matchesSnapshot(s Snapshot) bool {
	return backendName(s.Backend) == backendName(c.Config.Backend) && (s.BackendLocation == "" || s.BackendLocation == c.Config.Location())
}
func (c *Control) OpenBackend(ctx context.Context) error {
	cfg := c.Config
	kind := backendName(cfg.Backend)
	if checker, ok := c.Store.(interface {
		CheckExecutionBackend(context.Context, string, string) error
	}); ok {
		if err := checker.CheckExecutionBackend(ctx, kind, cfg.Location()); err != nil {
			return err
		}
	}
	needsKube := kind == "k8s"
	for _, r := range cfg.Rules {
		if r.TargetDriver != "http" {
			needsKube = true
		}
	}
	if needsKube {
		k, err := kubeClient(cfg.KubeConnection)
		if err != nil {
			return fmt.Errorf("Kubernetes executor or remediation target: %w", err)
		}
		c.kubeTarget = k
	}
	var executor Executor
	var err error
	switch kind {
	case "k8s":
		executor = &kubeExecutor{c.kubeTarget, cfg}
	case "local":
		executor, err = newLocalExecutor(ctx, c)
	case "docker":
		executor, err = newDockerExecutor(ctx, cfg)
	default:
		return errors.New("unsupported execution backend")
	}
	if err != nil {
		return err
	}
	c.Executor = executor
	return nil
}
func (c *Control) target(r Rule) ReleaseTarget {
	if r.TargetDriver == "http" {
		for _, active := range c.Config.Rules {
			if active.TargetDriver == "http" && active.TargetURL == r.TargetURL && active.TargetTokenEnv == r.TargetTokenEnv && active.Deployment == r.Deployment {
				return httpReleaseTarget{}
			}
		}
		return unavailableTarget{}
	}
	// A configured rule can be removed during a restart. Verification of a formerly
	// configured Kubernetes target then yields a data gap.
	if c.kubeTarget == nil {
		return unavailableTarget{}
	}
	return c.kubeTarget
}

type unavailableTarget struct{}

func (unavailableTarget) Observe(context.Context, Rule) (Deployment, error) {
	return Deployment{}, errors.New("release target unavailable")
}
func (unavailableTarget) Restore(context.Context, Rule, Deployment, string) error {
	return errors.New("release target unavailable")
}

type kubeExecutor struct {
	kube *Kubernetes
	cfg  Config
}

func (k *kubeExecutor) Ensure(ctx context.Context, t state.Task, s Snapshot) (Instance, error) {
	r, err := k.kube.Ensure(ctx, k.cfg, t, s)
	return podInstance(r), err
}
func podInstance(r kubeResource) Instance {
	return Instance{r.Metadata.UID, r.Metadata.Deleting == nil && r.Status.Phase == "Running", r.Metadata.Deleting != nil || r.exited()}
}
func (k *kubeExecutor) Inspect(ctx context.Context, t state.Task) (Instance, error) {
	var r kubeResource
	err := k.kube.request(ctx, "GET", "/api/v1/namespaces/"+k.cfg.Namespace+"/pods/"+podName(t), nil, &r)
	if hasStatus(err, 404) {
		return Instance{}, nil
	}
	if err != nil {
		return Instance{}, err
	}
	if !owns(r, k.cfg, t) {
		return Instance{}, errors.New("workload ownership mismatch")
	}
	return podInstance(r), nil
}
func (k *kubeExecutor) Stop(ctx context.Context, t state.Task) (bool, error) {
	return k.kube.Remove(ctx, k.cfg, t, false)
}
func (k *kubeExecutor) Release(ctx context.Context, t state.Task) (bool, error) {
	return k.kube.Remove(ctx, k.cfg, t, true)
}
func (k *kubeExecutor) Authenticate(ctx context.Context, t state.Task, token string) bool {
	return k.kube.Authenticate(ctx, k.cfg, t, token)
}
func (k *kubeExecutor) Close() error { return nil }
