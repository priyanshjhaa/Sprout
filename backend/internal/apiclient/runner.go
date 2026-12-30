package apiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/priyanshjhaa/Sprout/backend/internal/jobqueue"
	"github.com/priyanshjhaa/Sprout/backend/internal/wishlist"
)

// The runner API (/runner/v1). It answers only runner tokens, so a client made
// with a personal access token gets a 401 from everything in this file.

// Runner is how the API names the runner a runner token belongs to.
type Runner struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// RunnerSelf resolves a runner token.
func (c *Client) RunnerSelf(ctx context.Context) (Runner, error) {
	var self Runner
	err := c.do(ctx, http.MethodGet, "/runner/v1/self", nil, "", http.StatusOK, &self)
	return self, err
}

// ClaimJob asks for work and returns nil when there is none. The API holds the
// request open for a while before saying so.
func (c *Client) ClaimJob(ctx context.Context) (*jobqueue.Job, error) {
	var job jobqueue.Job
	found, err := c.poll(ctx, http.MethodPost, "/runner/v1/jobs/claim", maxJSONBytes, &job)
	if err != nil || !found {
		return nil, err
	}
	if job.ID == "" || (job.Kind == jobqueue.KindLaunch && job.Launch == nil) {
		return nil, &Error{Status: http.StatusOK, Code: "unexpected_response", Message: "The API offered a job without its details."}
	}
	return &job, nil
}

// maxWishListBytes allows for tens of thousands of apps.
const maxWishListBytes = 16 << 20

// Wishes returns the list of apps this runner should serve, or nil when it is
// still the version the caller has. The API holds the request open meanwhile.
func (c *Client) Wishes(ctx context.Context, have string) (*wishlist.List, error) {
	var list wishlist.List
	found, err := c.poll(ctx, http.MethodGet, "/runner/v1/apps?have="+url.QueryEscape(have), maxWishListBytes, &list)
	if err != nil || !found {
		return nil, err
	}
	// Acting on half an answer could stop every app.
	if list.Version == "" || list.Apps == nil {
		return nil, &Error{Status: http.StatusOK, Code: "unexpected_response", Message: "The API sent an incomplete list of apps."}
	}
	return &list, nil
}

// poll makes a request that may be answered "nothing yet" (204).
func (c *Client) poll(ctx context.Context, method, path string, limit int64, into any) (bool, error) {
	response, err := c.send(ctx, method, path, nil, "")
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent {
		return false, nil
	}
	return true, decode(response, http.StatusOK, limit, into)
}

func jobPath(id, action string) string {
	return "/runner/v1/jobs/" + url.PathEscape(id) + "/" + action
}

// JobHeartbeat tells the API this runner is still working on the job.
func (c *Client) JobHeartbeat(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, jobPath(id, "heartbeat"), nil, "", http.StatusNoContent, nil)
}

// JobInput downloads the archive a job works on: source to build, or a release
// to launch. It refuses more than limit bytes.
func (c *Client) JobInput(ctx context.Context, id string, limit int64) ([]byte, error) {
	return c.download(ctx, jobPath(id, "input"), limit)
}

// LiveRelease downloads a live release by its artifact ID.
func (c *Client) LiveRelease(ctx context.Context, artifactID string, limit int64) ([]byte, error) {
	return c.download(ctx, "/runner/v1/releases/"+url.PathEscape(artifactID), limit)
}

func (c *Client) download(ctx context.Context, path string, limit int64) ([]byte, error) {
	response, err := c.send(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, decode(response, http.StatusOK, maxJSONBytes, nil)
	}
	archive, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(archive)) > limit {
		return nil, errors.New("the API sent a larger archive than Sprout allows")
	}
	return archive, nil
}

// BuildInspected reports what kind of app a build's source turned out to be.
func (c *Client) BuildInspected(ctx context.Context, id, runtime string) error {
	return c.jobReport(ctx, id, "inspected", "runtime", runtime)
}

// BuildRelease uploads the finished release, which ends the build.
func (c *Client) BuildRelease(ctx context.Context, id string, archive []byte) error {
	return c.do(ctx, http.MethodPut, jobPath(id, "release"), bytes.NewReader(archive), "application/x-tar", http.StatusNoContent, nil)
}

// LaunchStage reports that a launch entered its next stage.
func (c *Client) LaunchStage(ctx context.Context, id, stage string) error {
	return c.jobReport(ctx, id, "stage", "stage", stage)
}

// LaunchLive reports that a launched app is healthy, which ends the launch.
func (c *Client) LaunchLive(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, jobPath(id, "live"), nil, "", http.StatusNoContent, nil)
}

// JobFailed ends the job with a stable failure code.
func (c *Client) JobFailed(ctx context.Context, id, code string) error {
	return c.jobReport(ctx, id, "failure", "code", code)
}

func (c *Client) jobReport(ctx context.Context, id, action, name, value string) error {
	encoded, err := json.Marshal(map[string]string{name: value})
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, jobPath(id, action), bytes.NewReader(encoded), "application/json", http.StatusNoContent, nil)
}
