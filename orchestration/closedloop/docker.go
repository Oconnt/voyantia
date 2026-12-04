package closedloop

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"voyantia/state"
)

type dockerExecutor struct {
	cfg     Config
	client  *http.Client
	api, ca string
}
type dockerContainer struct {
	ID     string `json:"Id"`
	Config struct {
		Labels map[string]string
		Image  string
	}
	State struct {
		Status  string
		Running bool
	}
}

func (d dockerContainer) instance() Instance {
	return Instance{ID: d.ID, Ready: d.State.Running && d.State.Status == "running", Exited: d.State.Status == "exited" || d.State.Status == "dead" || d.State.Status == "removing"}
}

type dockerStatus int

func (e dockerStatus) Error() string { return fmt.Sprintf("Docker Engine HTTP %d", e) }

func newDockerExecutor(ctx context.Context, cfg Config) (*dockerExecutor, error) {
	dial := net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dial.DialContext(ctx, "unix", cfg.DockerSocket)
	}}
	d := &dockerExecutor{cfg: cfg, client: &http.Client{Transport: transport, Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if cfg.RuntimeCA != "" {
		pem, err := os.ReadFile(cfg.RuntimeCA)
		if err != nil {
			return nil, err
		}
		if len(pem) > 64<<10 || !x509.NewCertPool().AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid runtime CA bundle")
		}
		d.ca = string(pem)
	}
	var version struct {
		APIVersion string `json:"ApiVersion"`
	}
	if err := d.request(ctx, "GET", "/version", nil, &version); err != nil {
		return nil, fmt.Errorf("connect to Docker Engine: %w", err)
	}
	if !regexp.MustCompile(`^1\.[0-9]+$`).MatchString(version.APIVersion) {
		return nil, errors.New("invalid Docker API version")
	}
	minor, err := strconv.Atoi(strings.TrimPrefix(version.APIVersion, "1."))
	if err != nil || minor < 44 {
		return nil, errors.New("Docker Engine API 1.44 or later required")
	}
	d.api = "/v" + version.APIVersion
	if _, err = d.network(ctx); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}
func (d *dockerExecutor) request(ctx context.Context, method, path string, body, out any) error {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+d.api+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return dockerStatus(res.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(out)
	}
	return nil
}
func (d *dockerExecutor) network(ctx context.Context) (string, error) {
	var n struct {
		ID       string `json:"Id"`
		Internal bool
		Driver   string
	}
	err := d.request(ctx, "GET", "/networks/"+url.PathEscape(d.cfg.DockerNetwork), nil, &n)
	if err != nil {
		return "", err
	}
	if n.ID == "" || !n.Internal || n.Driver != "bridge" {
		return "", errors.New("docker_network must be a dedicated internal bridge")
	}
	return n.ID, nil
}
func dockerName(t state.Task) string {
	return fmt.Sprintf("voyantia-%s-%s-g%d", t.Tenant, t.ID, t.Generation)
}
func dockerVolume(t state.Task) string { return "voyantia-" + t.Tenant + "-" + t.ID }
func dockerLabels(t state.Task) map[string]string {
	return map[string]string{"io.voyantia.tenant": t.Tenant, "io.voyantia.task": t.ID}
}
func dockerOwns(ls map[string]string, t state.Task) bool {
	return ls["io.voyantia.tenant"] == t.Tenant && ls["io.voyantia.task"] == t.ID
}

func (d *dockerExecutor) volume(ctx context.Context, t state.Task) error {
	var v struct {
		Name, Driver    string
		Labels, Options map[string]string
	}
	if err := d.request(ctx, "GET", "/volumes/"+dockerVolume(t), nil, &v); err != nil {
		return err
	}
	if v.Name != dockerVolume(t) || v.Driver != "local" || len(v.Options) != 0 || !dockerOwns(v.Labels, t) {
		return errors.New("Docker workspace ownership or driver mismatch")
	}
	return nil
}
func (d *dockerExecutor) container(ctx context.Context, t state.Task) (dockerContainer, error) {
	var r dockerContainer
	err := d.request(ctx, "GET", "/containers/"+dockerName(t)+"/json", nil, &r)
	if err != nil {
		return r, err
	}
	if !taskIDPattern.MatchString(r.ID) || !dockerOwns(r.Config.Labels, t) || r.Config.Labels["io.voyantia.generation"] != strconv.Itoa(t.Generation) {
		return dockerContainer{}, errors.New("Docker container ownership mismatch")
	}
	return r, nil
}
func (d *dockerExecutor) Ensure(ctx context.Context, t state.Task, s Snapshot) (Instance, error) {
	if !taskIDPattern.MatchString(t.ID) || t.Tenant != d.cfg.Tenant {
		return Instance{}, ErrConflict
	}
	network, err := d.network(ctx)
	if err != nil {
		return Instance{}, err
	}
	err = d.volume(ctx, t)
	if errors.Is(err, dockerStatus(404)) && t.Digest == "" {
		err = d.request(ctx, "POST", "/volumes/create", object{"Name": dockerVolume(t), "Driver": "local", "Labels": dockerLabels(t)}, nil)
		if err == nil || errors.Is(err, dockerStatus(409)) {
			err = d.volume(ctx, t)
		}
	}
	if err != nil {
		return Instance{}, err
	}
	existing, err := d.container(ctx, t)
	if errors.Is(err, dockerStatus(404)) {
		token := rand.Text()
		labels := dockerLabels(t)
		labels["io.voyantia.generation"] = strconv.Itoa(t.Generation)
		labels["io.voyantia.identity"] = Digest([]byte(token))
		config := object{
			"Image":      s.Image,
			"Entrypoint": []string{"/usr/local/bin/aiops"},
			"Cmd":        []string{"-ax-worker"},
			"User":       "65532:65532",
			"Labels":     labels,
			"Env": []string{
				"AX_TASK_ID=" + t.ID,
				"AX_GENERATION=" + strconv.Itoa(t.Generation),
				"AX_CONTROL_URL=" + d.cfg.API,
				"AX_WORKLOAD_TOKEN=" + token,
				"AX_CONTROL_CA=" + d.ca,
			},
			"HostConfig": object{
				"NetworkMode":    network,
				"ReadonlyRootfs": true,
				"CapDrop":        []string{"ALL"},
				"SecurityOpt":    []string{"no-new-privileges:true"},
				"Memory":         384 << 20,
				"NanoCpus":       int64(1e9),
				"PidsLimit":      128,
				"RestartPolicy":  object{"Name": "no"},
				"Mounts":         []object{{"Type": "volume", "Source": dockerVolume(t), "Target": "/workspace"}},
			},
		}
		err = d.request(ctx, "POST", "/containers/create?name="+dockerName(t), config, nil)
		if err == nil || errors.Is(err, dockerStatus(409)) {
			existing, err = d.container(ctx, t)
		}
	}
	if err != nil {
		return Instance{}, err
	}
	if existing.Config.Image != s.Image {
		return Instance{}, errors.New("Docker runtime image differs from snapshot")
	}
	if existing.State.Status == "created" {
		err = d.request(ctx, "POST", "/containers/"+existing.ID+"/start", nil, nil)
		if err != nil && !errors.Is(err, dockerStatus(304)) {
			return Instance{}, err
		}
		existing, err = d.container(ctx, t)
		if err != nil {
			return Instance{}, err
		}
	}
	return existing.instance(), nil
}
func (d *dockerExecutor) Inspect(ctx context.Context, t state.Task) (Instance, error) {
	r, err := d.container(ctx, t)
	if errors.Is(err, dockerStatus(404)) {
		return Instance{}, nil
	}
	return r.instance(), err
}
func (d *dockerExecutor) Stop(ctx context.Context, t state.Task) (bool, error) {
	r, err := d.container(ctx, t)
	if errors.Is(err, dockerStatus(404)) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if t.InstanceID != "" && r.ID != t.InstanceID {
		return false, ErrConflict
	}
	err = d.request(ctx, "DELETE", "/containers/"+r.ID+"?force=1", nil, nil)
	if err != nil && !errors.Is(err, dockerStatus(404)) {
		return false, err
	}
	return false, nil // observe actual disappearance before releasing or reattaching the volume
}
func (d *dockerExecutor) Release(ctx context.Context, t state.Task) (bool, error) {
	err := d.volume(ctx, t)
	if errors.Is(err, dockerStatus(404)) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	err = d.request(ctx, "DELETE", "/volumes/"+dockerVolume(t), nil, nil)
	if err != nil && !errors.Is(err, dockerStatus(404)) {
		return false, err
	}
	return true, nil
}
func (d *dockerExecutor) Authenticate(ctx context.Context, t state.Task, token string) bool {
	if token == "" {
		return false
	}
	r, err := d.container(ctx, t)
	return err == nil && r.ID == t.InstanceID && r.instance().Ready && hmac.Equal([]byte(Digest([]byte(token))), []byte(r.Config.Labels["io.voyantia.identity"]))
}
func (d *dockerExecutor) Close() error { d.client.CloseIdleConnections(); return nil }

func RunDockerWorkload(ctx context.Context) error {
	base, id, gen, token := os.Getenv("AX_CONTROL_URL"), os.Getenv("AX_TASK_ID"), os.Getenv("AX_GENERATION"), os.Getenv("AX_WORKLOAD_TOKEN")
	return runDockerWorkload(ctx, base, id, gen, token, os.Getenv("AX_CONTROL_CA"), "/workspace/run")
}
func runDockerWorkload(ctx context.Context, base, id, gen, token, pem, dir string) error {
	n, err := strconv.Atoi(gen)
	if err != nil || n < 1 || !taskIDPattern.MatchString(id) || token == "" || !httpsEndpoint(base) {
		return errors.New("invalid Docker workload identity")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if pem != "" {
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM([]byte(pem)) {
			return errors.New("invalid workload CA")
		}
	}
	client := &http.Client{Timeout: 85 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsConfig}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	return runRuntime(ctx, &workload{client: client, endpoint: base + "/v1/ax/runtime/" + id + "/", generation: gen, token: token}, dir, true)
}
