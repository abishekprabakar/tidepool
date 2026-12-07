// Package client is the Go client for the coordinator's REST API. The CLI and
// the workers both use it.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// requestTimeout bounds one HTTP request. Every call is a short database
// operation on the other side.
const requestTimeout = 30 * time.Second

// maxResponseBytes bounds how much of a reply is read.
const maxResponseBytes = 64 << 20

// Client talks to one coordinator.
type Client struct {
	baseURL    string
	httpClient *http.Client
}

// New returns a client for the coordinator at baseURL, for example
// "http://localhost:8080".
func New(baseURL string) *Client {
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{Timeout: requestTimeout},
	}
}

// StatusError is a non-2xx reply from the coordinator.
type StatusError struct {
	StatusCode int
	Code       string // api.CodeLeaseLost, api.CodeNotFound or empty
	Message    string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("coordinator replied %d: %s", e.StatusCode, e.Message)
}

// Is lets callers write errors.Is(err, api.ErrLeaseLost) and
// errors.Is(err, api.ErrNotFound) without looking at codes.
func (e *StatusError) Is(target error) bool {
	switch target {
	case api.ErrLeaseLost:
		return e.Code == api.CodeLeaseLost
	case api.ErrNotFound:
		return e.Code == api.CodeNotFound
	case api.ErrInvalidRequest:
		return e.Code == api.CodeInvalidRequest
	default:
		return false
	}
}

// Temporary reports whether sending the same request again later could
// succeed: the coordinator had a problem of its own, as opposed to rejecting
// the request.
func (e *StatusError) Temporary() bool {
	return e.StatusCode >= 500
}

// do sends one request and returns the status code and the reply body. A
// non-2xx reply is returned as a *StatusError. requestBody may be nil.
func (c *Client) do(ctx context.Context, method string, path string, requestBody any) (int, []byte, error) {
	var bodyReader io.Reader
	if requestBody != nil {
		encoded, err := json.Marshal(requestBody)
		if err != nil {
			return 0, nil, fmt.Errorf("encode request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %w", err)
	}
	if requestBody != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := c.httpClient.Do(request)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: read reply: %w", method, path, err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return response.StatusCode, nil, decodeStatusError(response.StatusCode, body)
	}
	return response.StatusCode, body, nil
}

func decodeStatusError(statusCode int, body []byte) *StatusError {
	statusErr := &StatusError{StatusCode: statusCode}
	var reply api.ErrorResponse
	if err := json.Unmarshal(body, &reply); err == nil && reply.Message != "" {
		statusErr.Code = reply.Code
		statusErr.Message = reply.Message
		return statusErr
	}
	// Not the coordinator's own error format, for example a proxy's page.
	statusErr.Message = strings.TrimSpace(string(body))
	if statusErr.Message == "" {
		statusErr.Message = http.StatusText(statusCode)
	}
	return statusErr
}

// doJSON sends a request and decodes a JSON reply into result.
func (c *Client) doJSON(ctx context.Context, method string, path string, requestBody any, result any) error {
	_, body, err := c.do(ctx, method, path, requestBody)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, result); err != nil {
		return fmt.Errorf("%s %s: decode reply: %w", method, path, err)
	}
	return nil
}

// Ping checks that the coordinator is up and can reach its database.
func (c *Client) Ping(ctx context.Context) error {
	_, _, err := c.do(ctx, http.MethodGet, "/healthz", nil)
	return err
}

// Info returns the coordinator's settings.
func (c *Client) Info(ctx context.Context) (api.CoordinatorInfo, error) {
	var reply api.CoordinatorInfo
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/info", nil, &reply)
	return reply, err
}

// ------------------------------------------------------------ for the CLI

// Submit sends a regression and returns its id.
func (c *Client) Submit(ctx context.Context, spec *api.RegressionSpec) (api.SubmitResponse, error) {
	var reply api.SubmitResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/regressions", spec, &reply)
	return reply, err
}

// RegressionStatus returns the progress of a regression.
func (c *Client) RegressionStatus(ctx context.Context, regressionID int64) (api.RegressionStatus, error) {
	var reply api.RegressionStatus
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/v1/regressions/%d", regressionID), nil, &reply)
	return reply, err
}

// Regressions returns the most recent regressions, newest first.
func (c *Client) Regressions(ctx context.Context) ([]api.RegressionStatus, error) {
	var reply api.RegressionList
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/regressions", nil, &reply)
	return reply.Regressions, err
}

// RegressionMetrics returns where the time of a regression went.
func (c *Client) RegressionMetrics(ctx context.Context, regressionID int64) (api.RegressionMetrics, error) {
	var reply api.RegressionMetrics
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/v1/regressions/%d/metrics", regressionID), nil, &reply)
	return reply, err
}

// Jobs returns the jobs of a regression in queue order.
func (c *Client) Jobs(ctx context.Context, regressionID int64) ([]api.Job, error) {
	var reply api.JobList
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/v1/regressions/%d/jobs", regressionID), nil, &reply)
	return reply.Jobs, err
}

// Attempts returns every lease granted on the jobs of a regression.
func (c *Client) Attempts(ctx context.Context, regressionID int64) ([]api.Attempt, error) {
	var reply api.AttemptList
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/v1/regressions/%d/attempts", regressionID), nil, &reply)
	return reply.Attempts, err
}

// FailureGroups returns the failures of a regression grouped by cause, the
// largest group first.
func (c *Client) FailureGroups(ctx context.Context, regressionID int64) ([]api.FailureGroup, error) {
	var reply api.FailureGroupList
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/v1/regressions/%d/failures", regressionID), nil, &reply)
	return reply.Groups, err
}

// TestStats returns per-test counts and flakiness rates: for one regression,
// or over every regression if regressionID is 0.
func (c *Client) TestStats(ctx context.Context, regressionID int64) ([]api.TestStats, error) {
	path := "/api/v1/tests"
	if regressionID != 0 {
		path = fmt.Sprintf("/api/v1/regressions/%d/tests", regressionID)
	}
	var reply api.TestStatsList
	err := c.doJSON(ctx, http.MethodGet, path, nil, &reply)
	return reply.Tests, err
}

// Job returns one job with its attempts.
func (c *Client) Job(ctx context.Context, jobID int64) (api.JobDetail, error) {
	var reply api.JobDetail
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d", jobID), nil, &reply)
	return reply, err
}

// JobLog returns the log of a job that has a result. For a job that was run
// again it is the log of the run its verdict describes, the first failing
// run of a failed or flaky job.
func (c *Client) JobLog(ctx context.Context, jobID int64) (string, error) {
	_, body, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d/log", jobID), nil)
	return string(body), err
}

// JobRunLog returns the log of one run of a job; runs are numbered from 1.
func (c *Client) JobRunLog(ctx context.Context, jobID int64, run int) (string, error) {
	_, body, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d/log?run=%d", jobID, run), nil)
	return string(body), err
}

// CacheEntry returns what is stored under a cache key.
func (c *Client) CacheEntry(ctx context.Context, key string) (api.CacheEntry, error) {
	var reply api.CacheEntry
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/cache/"+url.PathEscape(key), nil, &reply)
	return reply, err
}

// ------------------------------------------------------------ for workers

// Claim asks for a job. It returns nil, with no error, when the queue is
// empty.
func (c *Client) Claim(ctx context.Context, workerID string) (*api.Lease, error) {
	statusCode, body, err := c.do(ctx, http.MethodPost, "/api/v1/leases", api.LeaseRequest{WorkerID: workerID})
	if err != nil {
		return nil, err
	}
	if statusCode == http.StatusNoContent {
		return nil, nil
	}
	var lease api.Lease
	if err := json.Unmarshal(body, &lease); err != nil {
		return nil, fmt.Errorf("decode lease: %w", err)
	}
	return &lease, nil
}

// Heartbeat extends a lease. It returns an error matching api.ErrLeaseLost
// if the lease is no longer valid.
func (c *Client) Heartbeat(ctx context.Context, jobID int64, leaseToken string) error {
	_, _, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/jobs/%d/heartbeat", jobID),
		api.HeartbeatRequest{LeaseToken: leaseToken})
	return err
}

// CacheLookup asks whether the result of a leased job is already known. On
// a hit the coordinator has finished the job and the worker must not run or
// report it. It returns an error matching api.ErrLeaseLost if the lease is
// no longer valid.
func (c *Client) CacheLookup(ctx context.Context, jobID int64, leaseToken string, environment api.CacheEnvironment) (api.CacheLookupResponse, error) {
	var reply api.CacheLookupResponse
	err := c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/v1/jobs/%d/cache-lookup", jobID),
		api.CacheLookupRequest{LeaseToken: leaseToken, Environment: environment}, &reply)
	return reply, err
}

// Report hands in the result of a leased job. It returns an error matching
// api.ErrLeaseLost if the lease is no longer valid; the result was then not
// stored.
func (c *Client) Report(ctx context.Context, jobID int64, report api.ResultReport) error {
	_, _, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/jobs/%d/result", jobID), report)
	return err
}
