package closedloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"voyantia/skills"
)

const mcpURL = "http://127.0.0.1:8091/mcp"

type workload struct {
	client                          *http.Client
	endpoint, tokenFile, generation string
	token                           string
}

func localWorkload() (*workload, error) {
	api, id, gen := os.Getenv("AX_CONTROL_URL"), os.Getenv("AX_TASK_ID"), os.Getenv("AX_GENERATION")
	n, err := strconv.Atoi(gen)
	if err != nil || n < 1 || !regexp.MustCompile("^[0-9a-f]{64}$").MatchString(id) || !httpsEndpoint(api) {
		return nil, errors.New("invalid workload identity configuration")
	}
	client, err := trustedClient("/var/run/ax/ca.crt")
	if err != nil {
		return nil, err
	}
	client.Timeout = 85 * time.Second
	return &workload{client: client, endpoint: strings.TrimRight(api, "/") + "/v1/ax/runtime/" + id + "/", tokenFile: "/var/run/ax/token", generation: gen}, nil
}
func (w *workload) call(ctx context.Context, op string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", w.endpoint+op, bytes.NewReader(b))
	if err != nil {
		return err
	}
	token := w.token
	if w.tokenFile != "" {
		raw, err := os.ReadFile(w.tokenFile)
		if err != nil {
			return err
		}
		token = strings.TrimSpace(string(raw))
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-AX-Generation", w.generation)
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("AX %s returned %d", op, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out)
}

func sidecarHandler(w *workload) http.Handler {
	return skills.TaskToolHandler(w.toolCall)
}
func (w *workload) toolCall(ctx context.Context, name string, args skills.TaskToolArgs) (json.RawMessage, error) {
	var raw json.RawMessage
	err := w.call(ctx, name, args, &raw)
	return raw, err
}
func ServeTools(ctx context.Context) error {
	w, err := localWorkload()
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", "127.0.0.1:8091")
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", sidecarHandler(w))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	err = server.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
