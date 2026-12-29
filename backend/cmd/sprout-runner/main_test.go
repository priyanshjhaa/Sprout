package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/priyanshjhaa/Sprout/backend/internal/runner"
)

var goodToken = tokenPrefix + strings.Repeat("a", 52)

func tokenFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func runCheck(address, path string) (code int, stdout, stderr string) {
	env := map[string]string{"SPROUT_API_URL": address, "SPROUT_RUNNER_TOKEN_FILE": path}
	var out, errs bytes.Buffer
	code = run(context.Background(), []string{"check"}, func(key string) string { return env[key] }, &out, &errs)
	return code, out.String(), errs.String()
}

func TestTokenPrefixMatchesServer(t *testing.T) {
	if tokenPrefix != runner.Prefix {
		t.Fatalf("tokenPrefix %q drifted from runner.Prefix %q", tokenPrefix, runner.Prefix)
	}
}

func TestCheck(t *testing.T) {
	answer := func(status int, body string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/runner/v1/self" || r.Header.Get("Authorization") != "Bearer "+goodToken {
				t.Errorf("unexpected request %s", r.URL.Path)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(server.Close)
		return server
	}
	path := tokenFile(t, goodToken+"\n", 0o600)
	for name, tc := range map[string]struct {
		server *httptest.Server
		code   int
		want   string
	}{
		"recognised": {answer(200, `{"id":"r1","name":"vps-1"}`), 0, "vps-1"},
		"revoked":    {answer(401, `{"error":{"code":"runner_unauthenticated","message":"x"}}`), 2, "refused"},
		// Sprout being unwell is worth retrying; a refused token is not.
		"unavailable": {answer(503, `{"error":{"code":"runner_lookup_unavailable","message":"x"}}`), 1, "cannot confirm"},
	} {
		code, stdout, stderr := runCheck(tc.server.URL, path)
		if code != tc.code || !strings.Contains(stdout+stderr, tc.want) {
			t.Errorf("%s: code %d, %q %q", name, code, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, goodToken) {
			t.Errorf("%s: the token was printed", name)
		}
	}
}

func TestBadConfigurationNeverReachesTheNetwork(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a request was sent") }))
	defer server.Close()
	private := tokenFile(t, goodToken, 0o600)
	for name, tc := range map[string]struct{ address, path, want string }{
		"no address":      {"", private, "required"},
		"no token file":   {server.URL, "", "required"},
		"missing file":    {server.URL, private + "-missing", "no such file"},
		"readable token":  {server.URL, tokenFile(t, goodToken, 0o644), "other users"},
		"a person's":      {server.URL, tokenFile(t, "sprout_pat_"+strings.Repeat("a", 52), 0o600), "does not hold a runner token"},
		"plain http away": {"http://sprout.example", private, "plain http"},
	} {
		code, stdout, stderr := runCheck(tc.address, tc.path)
		if code != 2 || !strings.Contains(stderr, tc.want) || strings.Contains(stdout+stderr, strings.Repeat("a", 52)) {
			t.Errorf("%s: code %d, %q", name, code, stderr)
		}
	}
}

// The runner's machine is assumed to be the one that gets broken into, so the
// program on it must not even contain the means to talk to the database or to
// manage users.
func TestRunnerDoesNotLinkTheDatabase(t *testing.T) {
	output, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"jackc/pgx", "internal/database", "clerk"} {
		if strings.Contains(string(output), banned) {
			t.Errorf("sprout-runner links %s", banned)
		}
	}
}
