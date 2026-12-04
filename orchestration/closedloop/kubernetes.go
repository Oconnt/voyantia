package closedloop

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"voyantia/state"
)

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount/"

type object = map[string]any
type Kubernetes struct {
	URL       string
	Client    *http.Client
	TokenFile string
}
type apiError int

func (e apiError) Error() string         { return fmt.Sprintf("Kubernetes HTTP %d", e) }
func hasStatus(err error, code int) bool { return errors.Is(err, apiError(code)) }
func trustedClient(ca string) (*http.Client, error) {
	pem, err := os.ReadFile(ca)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("invalid CA certificate")
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}}, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}
func InCluster() (*Kubernetes, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	if host == "" {
		return nil, fmt.Errorf("AX control plane requires Kubernetes service address")
	}
	if port == "" {
		port = "443"
	}
	client, err := trustedClient(saDir + "ca.crt")
	if err != nil {
		return nil, err
	}
	return &Kubernetes{"https://" + net.JoinHostPort(host, port), client, saDir + "token"}, nil
}
func (k *Kubernetes) request(ctx context.Context, method, path string, input, output any) error {
	var body []byte
	var err error
	if input != nil {
		body, err = json.Marshal(input)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, k.URL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	token, err := os.ReadFile(k.TokenFile)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if method == "PATCH" {
		req.Header.Set("Content-Type", "application/json-patch+json")
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.Client.Do(req)
	if err != nil {
		return fmt.Errorf("Kubernetes transport: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apiError(resp.StatusCode)
	}
	if output != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(output)
	}
	return nil
}

type kubeResource struct {
	Metadata struct {
		Name     string            `json:"name"`
		UID      string            `json:"uid"`
		Labels   map[string]string `json:"labels"`
		Deleting *time.Time        `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Phase             string `json:"phase"`
		ContainerStatuses []struct {
			Name  string
			State struct{ Terminated *struct{ ExitCode int } }
		} `json:"containerStatuses"`
	} `json:"status"`
}

func podName(t state.Task) string    { return fmt.Sprintf("ax-%s-%d", t.ID[:32], t.Generation) }
func volumeName(t state.Task) string { return "ws-" + t.ID[:32] }
func labels(c Config, t state.Task) map[string]string {
	return map[string]string{"app": "voyantia-sandbox", "voyantia.io/tenant": c.Tenant, "voyantia.io/task-a": t.ID[:32], "voyantia.io/task-b": t.ID[32:]}
}
func owns(r kubeResource, c Config, t state.Task) bool {
	for k, v := range labels(c, t) {
		if r.Metadata.Labels[k] != v {
			return false
		}
	}
	return r.Metadata.UID != ""
}
func (k *Kubernetes) ensure(ctx context.Context, path, name string, spec object, c Config, t state.Task) (kubeResource, error) {
	var r kubeResource
	err := k.request(ctx, "GET", path+"/"+name, nil, &r)
	if hasStatus(err, 404) {
		err = k.request(ctx, "POST", path, spec, &r)
		if hasStatus(err, 409) {
			err = k.request(ctx, "GET", path+"/"+name, nil, &r)
		}
	}
	if err == nil && !owns(r, c, t) {
		err = errors.New("sandbox resource ownership mismatch")
	}
	return r, err
}
func (k *Kubernetes) Ensure(ctx context.Context, c Config, t state.Task, s Snapshot) (kubeResource, error) {
	if err := k.checkIsolation(ctx, c); err != nil {
		return kubeResource{}, err
	}
	base := "/api/v1/namespaces/" + c.Namespace
	pvc := object{"accessModes": []string{"ReadWriteOncePod"}, "resources": object{"requests": object{"storage": "1Gi"}}}
	if c.StorageClass != "" {
		pvc["storageClassName"] = c.StorageClass
	}
	_, err := k.ensure(ctx, base+"/persistentvolumeclaims", volumeName(t), object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": object{"name": volumeName(t), "labels": labels(c, t)}, "spec": pvc}, c, t)
	if err != nil {
		return kubeResource{}, err
	}
	security := object{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": object{"drop": []string{"ALL"}}}
	identity := object{"name": "identity", "mountPath": "/var/run/ax", "readOnly": true}
	container := func(name, role string) object {
		return object{"name": name, "image": s.Image, "args": []string{role}, "securityContext": security, "env": []object{{"name": "AX_CONTROL_URL", "value": c.API}, {"name": "AX_TASK_ID", "value": t.ID}, {"name": "AX_GENERATION", "value": fmt.Sprint(t.Generation)}}, "volumeMounts": []object{identity}, "resources": object{"requests": object{"cpu": "50m", "memory": "64Mi"}, "limits": object{"cpu": "1", "memory": "384Mi"}}}
	}
	runtime := container("runtime", "-ax-runtime")
	runtime["volumeMounts"] = []object{identity, {"name": "workspace", "mountPath": "/workspace"}}
	sidecar := container("tools", "-ax-tools")
	spec := object{"restartPolicy": "Never", "automountServiceAccountToken": false, "serviceAccountName": "voyantia-sandbox", "enableServiceLinks": false, "terminationGracePeriodSeconds": 10,
		"securityContext": object{"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532, "fsGroup": 65532, "seccompProfile": object{"type": "RuntimeDefault"}},
		"containers":      []object{runtime, sidecar}, "volumes": []object{{"name": "workspace", "persistentVolumeClaim": object{"claimName": volumeName(t)}}, {"name": "identity", "projected": object{"sources": []object{{"serviceAccountToken": object{"path": "token", "audience": "voyantia-ax", "expirationSeconds": 600}}, {"configMap": object{"name": c.CAConfigMap, "items": []object{{"key": "ca.crt", "path": "ca.crt"}}}}}}}}}
	return k.ensure(ctx, base+"/pods", podName(t), object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": podName(t), "labels": labels(c, t)}, "spec": spec}, c, t)
}

// Remove only the observed UID. Wait for actual disappearance before reattaching the workspace.
func (k *Kubernetes) Remove(ctx context.Context, c Config, t state.Task, volume bool) (bool, error) {
	resource, name := "pods", podName(t)
	if volume {
		resource, name = "persistentvolumeclaims", volumeName(t)
	}
	path := "/api/v1/namespaces/" + c.Namespace + "/" + resource + "/" + name
	var r kubeResource
	err := k.request(ctx, "GET", path, nil, &r)
	if hasStatus(err, 404) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !owns(r, c, t) || (!volume && t.InstanceID != "" && t.InstanceID != r.Metadata.UID) {
		return false, errors.New("refuse cleanup of a different resource")
	}
	if r.Metadata.Deleting != nil {
		return false, nil
	}
	err = k.request(ctx, "DELETE", path, object{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": object{"uid": r.Metadata.UID}}, nil)
	if hasStatus(err, 404) {
		return true, nil
	}
	return false, err
}
func (k *Kubernetes) Authenticate(ctx context.Context, c Config, t state.Task, token string) bool {
	if token == "" || t.InstanceID == "" || t.Sandbox != "running" {
		return false
	}
	var review struct {
		Status struct {
			Authenticated bool
			Audiences     []string
			User          struct {
				Username string
				Extra    map[string][]string
			}
		}
	}
	err := k.request(ctx, "POST", "/apis/authentication.k8s.io/v1/tokenreviews", object{"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview", "spec": object{"token": token, "audiences": []string{"voyantia-ax"}}}, &review)
	st := review.Status
	ids := st.User.Extra["authentication.kubernetes.io/pod-uid"]
	return err == nil && st.Authenticated && len(st.Audiences) == 1 && st.Audiences[0] == "voyantia-ax" && st.User.Username == "system:serviceaccount:"+c.Namespace+":voyantia-sandbox" && len(ids) == 1 && ids[0] == t.InstanceID
}

func (r kubeResource) exited() bool {
	if r.Status.Phase == "Failed" || r.Status.Phase == "Succeeded" {
		return true
	}
	for _, c := range r.Status.ContainerStatuses {
		if c.State.Terminated != nil {
			return true
		}
	}
	return false
}

// The task namespace is dedicated to isolated workloads. Additional egress policies are
// additive in Kubernetes, so an unexpected policy must block provisioning.
func (k *Kubernetes) checkIsolation(ctx context.Context, c Config) error {
	var list struct {
		Items []struct {
			Metadata struct{ Name string }
			Spec     struct {
				Selector map[string]any `json:"podSelector"`
				Types    []string       `json:"policyTypes"`
				Ingress  []json.RawMessage
				Egress   []struct {
					To []struct {
						Namespace struct {
							Labels map[string]string `json:"matchLabels"`
						} `json:"namespaceSelector"`
						Pod struct {
							Labels map[string]string `json:"matchLabels"`
						} `json:"podSelector"`
					}
					Ports []struct {
						Port     int
						Protocol string
						EndPort  *int
					}
				}
			}
		}
	}
	if err := k.request(ctx, "GET", "/apis/networking.k8s.io/v1/namespaces/"+c.Namespace+"/networkpolicies", nil, &list); err != nil {
		return err
	}
	forbidden := errors.New("task namespace network isolation policy mismatch")
	if len(list.Items) != 1 {
		return forbidden
	}
	p := list.Items[0]
	if p.Metadata.Name != "voyantia-isolation" || len(p.Spec.Selector) != 0 || len(p.Spec.Ingress) != 0 || len(p.Spec.Egress) != 2 || !slices.Contains(p.Spec.Types, "Ingress") || !slices.Contains(p.Spec.Types, "Egress") {
		return forbidden
	}
	dns, control := false, false
	for _, rule := range p.Spec.Egress {
		if len(rule.To) != 1 || len(rule.Ports) == 0 {
			return forbidden
		}
		peer := rule.To[0]
		ns := peer.Namespace.Labels["kubernetes.io/metadata.name"]
		for _, port := range rule.Ports {
			if port.EndPort != nil {
				return forbidden
			}
			switch {
			case ns == c.ControlNamespace && peer.Pod.Labels["app"] == "voyantia-control" && port.Port == 8080 && port.Protocol == "TCP":
				control = true
			case ns == "kube-system" && peer.Pod.Labels["k8s-app"] == "kube-dns" && port.Port == 53 && (port.Protocol == "TCP" || port.Protocol == "UDP"):
				dns = true
			default:
				return forbidden
			}
		}
	}
	if !dns || !control {
		return forbidden
	}
	return nil
}

func (k *Kubernetes) Observe(ctx context.Context, r Rule) (Deployment, error) {
	var d Deployment
	var result struct {
		Metadata struct {
			UID, ResourceVersion string
			Generation           int64
			Annotations          map[string]string
		}
		Spec struct {
			Replicas *int
			Template struct {
				Spec struct {
					Containers []struct{ Name, Image string }
				}
			}
		}
		Status struct {
			ObservedGeneration                                int64
			ReadyReplicas, UpdatedReplicas, AvailableReplicas int
		}
	}
	err := k.request(ctx, "GET", deploymentPath(r), nil, &result)
	if err != nil {
		return d, err
	}
	for i, container := range result.Spec.Template.Spec.Containers {
		if container.Name == r.Container {
			d = Deployment{HasAnnotations: result.Metadata.Annotations != nil, UID: result.Metadata.UID, Version: result.Metadata.ResourceVersion, Image: container.Image, Index: i, ActionID: result.Metadata.Annotations["voyantia.io/action"]}
			n := result.Spec.Replicas
			d.Ready = n != nil && *n > 0 && result.Status.ObservedGeneration >= result.Metadata.Generation && result.Status.ReadyReplicas == *n && result.Status.UpdatedReplicas == *n && result.Status.AvailableReplicas == *n
			return d, nil
		}
	}
	return d, errors.New("configured container not found")
}
func deploymentPath(r Rule) string {
	return "/apis/apps/v1/namespaces/" + r.Namespace + "/deployments/" + r.Deployment
}

func (k *Kubernetes) Restore(ctx context.Context, r Rule, target Deployment, action string) error {
	// JSON Patch tests fence the external resource even across an ambiguous HTTP response.
	idx := fmt.Sprintf("/spec/template/spec/containers/%d", target.Index)
	patch := []object{{"op": "test", "path": "/metadata/uid", "value": target.UID}, {"op": "test", "path": "/metadata/resourceVersion", "value": target.Version}, {"op": "test", "path": idx + "/name", "value": r.Container}, {"op": "test", "path": idx + "/image", "value": target.Image}, {"op": "replace", "path": idx + "/image", "value": r.RestoreImage}}
	if !target.HasAnnotations {
		patch = append(patch, object{"op": "add", "path": "/metadata/annotations", "value": object{}})
	}
	patch = append(patch, object{"op": "add", "path": "/metadata/annotations/voyantia.io~1action", "value": action})
	return k.request(ctx, "PATCH", deploymentPath(r), patch, nil)
}

func kubeClient(conn *KubeConnection) (*Kubernetes, error) {
	if conn == nil {
		return InCluster()
	}
	client, err := trustedClient(conn.CAFile)
	if err != nil {
		return nil, err
	}
	return &Kubernetes{URL: strings.TrimRight(conn.URL, "/"), Client: client, TokenFile: conn.TokenFile}, nil
}
