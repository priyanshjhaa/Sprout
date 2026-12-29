package apiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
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

// ClaimBuild asks for a build and returns its ID, or "" when there is none.
// The API holds the request open for a while before saying there is none.
func (c *Client) ClaimBuild(ctx context.Context) (string, error) {
	response, err := c.send(ctx, http.MethodPost, "/runner/v1/builds/claim", nil, "")
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent {
		return "", nil
	}
	var claimed struct {
		ID string `json:"id"`
	}
	if err := decode(response, http.StatusOK, &claimed); err != nil {
		return "", err
	}
	if claimed.ID == "" {
		return "", &Error{Status: response.StatusCode, Code: "unexpected_response", Message: "The API offered a build without an ID."}
	}
	return claimed.ID, nil
}

func buildPath(id, action string) string {
	return "/runner/v1/builds/" + url.PathEscape(id) + "/" + action
}

// BuildHeartbeat tells the API this runner is still working on the build.
func (c *Client) BuildHeartbeat(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, buildPath(id, "heartbeat"), nil, "", http.StatusNoContent, nil)
}

// BuildSource downloads the archive to build, refusing more than limit bytes.
func (c *Client) BuildSource(ctx context.Context, id string, limit int64) ([]byte, error) {
	response, err := c.send(ctx, http.MethodGet, buildPath(id, "source"), nil, "")
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, decode(response, http.StatusOK, nil)
	}
	archive, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(archive)) > limit {
		return nil, errors.New("the API sent more source than an upload may hold")
	}
	return archive, nil
}

// BuildInspected reports what kind of app the source turned out to be.
func (c *Client) BuildInspected(ctx context.Context, id, runtime string) error {
	return c.buildReport(ctx, id, "inspected", map[string]string{"runtime": runtime})
}

// BuildFailed ends the build with a stable failure code.
func (c *Client) BuildFailed(ctx context.Context, id, code string) error {
	return c.buildReport(ctx, id, "failure", map[string]string{"code": code})
}

func (c *Client) buildReport(ctx context.Context, id, action string, body map[string]string) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, buildPath(id, action), bytes.NewReader(encoded), "application/json", http.StatusNoContent, nil)
}

// BuildRelease uploads the finished release, which ends the build.
func (c *Client) BuildRelease(ctx context.Context, id string, archive []byte) error {
	return c.do(ctx, http.MethodPut, buildPath(id, "release"), bytes.NewReader(archive), "application/x-tar", http.StatusNoContent, nil)
}
