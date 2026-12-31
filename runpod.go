package gogpupodguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultRunPodBaseURL is the base URL of the current RunPod REST API.
const DefaultRunPodBaseURL = "https://rest.runpod.io/v1"

// RunPodPod represents the relevant fields of a pod returned by the RunPod
// REST API.
//
// DesiredStatus is only the state RunPod aims for. PublicIP and PortMappings
// stay empty while the pod is still initializing.
type RunPodPod struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	CostPerHr     json.Number    `json:"costPerHr"`
	DesiredStatus string         `json:"desiredStatus"`
	PublicIP      string         `json:"publicIp"`
	PortMappings  map[string]any `json:"portMappings"`
}

// RunPodPodTemplate holds the GPU template parameters required to create a
// pod. GPUTypeID and ImageName are mandatory for RunPod.Create.
type RunPodPodTemplate struct {
	GPUTypeID string
	ImageName string
}

// RunPod is a Provider backed by the RunPod REST API.
//
// APIKey must be supplied by the caller (usually from an environment
// variable); it is sent as an Authorization header and never included in
// error messages. BaseURL defaults to DefaultRunPodBaseURL and HTTPClient
// defaults to a client that gives up on a request after thirty seconds.
// Redirects are never followed, also when HTTPClient would follow them.
type RunPod struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
	Template   RunPodPodTemplate
}

// NewRunPod returns a RunPod provider for baseURL and apiKey. An empty
// baseURL selects DefaultRunPodBaseURL.
func NewRunPod(baseURL, apiKey string) *RunPod {
	return &RunPod{BaseURL: baseURL, APIKey: apiKey}
}

var defaultHTTPClient = &http.Client{Timeout: 30 * time.Second}

// client returns a copy of the configured client that never follows a redirect.
// Go turns a redirected DELETE or POST into a GET, whose success would look
// like a deleted pod while the pod is still charging. A redirect is therefore
// reported as an unexpected status.
func (r *RunPod) client() *http.Client {
	client := *defaultHTTPClient
	if r.HTTPClient != nil {
		client = *r.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client
}

func (r *RunPod) base() string {
	base := r.BaseURL
	if base == "" {
		base = DefaultRunPodBaseURL
	}
	return strings.TrimSuffix(base, "/")
}

func (r *RunPod) Create(ctx context.Context, name string) (Pod, error) {
	if r.Template.GPUTypeID == "" || r.Template.ImageName == "" {
		return Pod{}, errors.New("gogpupodguard: RunPod requires GPUTypeID and ImageName")
	}
	body := struct {
		Name       string   `json:"name"`
		ImageName  string   `json:"imageName"`
		GPUTypeIDs []string `json:"gpuTypeIds"`
		GPUCount   int      `json:"gpuCount"`
	}{
		Name:       name,
		ImageName:  r.Template.ImageName,
		GPUTypeIDs: []string{r.Template.GPUTypeID},
		GPUCount:   1,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Pod{}, fmt.Errorf("gogpupodguard: encode create request: %w", err)
	}
	resp, err := r.request(ctx, http.MethodPost, "/pods", bytes.NewReader(payload))
	if err != nil {
		return Pod{}, err
	}
	defer resp.Body.Close()
	var rp RunPodPod
	if err := json.NewDecoder(resp.Body).Decode(&rp); err != nil {
		return Pod{}, fmt.Errorf("gogpupodguard: decode create response: %w", err)
	}
	return podFromRunPod(rp), nil
}

func (r *RunPod) List(ctx context.Context) ([]Pod, error) {
	resp, err := r.request(ctx, http.MethodGet, "/pods", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var listed []RunPodPod
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		return nil, fmt.Errorf("gogpupodguard: decode list response: %w", err)
	}
	pods := make([]Pod, 0, len(listed))
	for _, rp := range listed {
		pods = append(pods, podFromRunPod(rp))
	}
	return pods, nil
}

func (r *RunPod) Get(ctx context.Context, id string) (Pod, error) {
	if id == "" {
		return Pod{}, errNoPodID
	}
	path := "/pods/" + url.PathEscape(id)
	resp, err := r.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return Pod{}, err
	}
	defer resp.Body.Close()
	var rp RunPodPod
	if err := json.NewDecoder(resp.Body).Decode(&rp); err != nil {
		return Pod{}, fmt.Errorf("gogpupodguard: decode get response: %w", err)
	}
	return podFromRunPod(rp), nil
}

func (r *RunPod) Delete(ctx context.Context, id string) error {
	if id == "" {
		return errNoPodID
	}
	path := "/pods/" + url.PathEscape(id)
	resp, err := r.request(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
		return fmt.Errorf("gogpupodguard: read delete response: %w", err)
	}
	return nil
}

func (r *RunPod) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	u := r.base() + path
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, fmt.Errorf("gogpupodguard: create request: %w", err)
	}
	if r.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.APIKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("gogpupodguard: request failed: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if _, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096)); readErr != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("gogpupodguard: unexpected status %d (read body: %v)", resp.StatusCode, readErr)
		}
		resp.Body.Close()
		return nil, fmt.Errorf("gogpupodguard: unexpected status %d", resp.StatusCode)
	}
	return resp, nil
}

func podFromRunPod(rp RunPodPod) Pod {
	// A missing or invalid price becomes zero, which Guard refuses when a
	// spending limit is set.
	hourlyUSD, err := rp.CostPerHr.Float64()
	if err != nil {
		hourlyUSD = 0
	}
	return Pod{
		ID:        rp.ID,
		Name:      rp.Name,
		HourlyUSD: hourlyUSD,
		Ready:     rp.DesiredStatus == "RUNNING" && (rp.PublicIP != "" || len(rp.PortMappings) > 0),
	}
}
