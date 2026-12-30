package config

import (
	"slices"
	"strings"
	"testing"
)

const testDatabaseURL = "postgresql://sprout:local-password@127.0.0.1:5432/sprout"

func lookup(values map[string]string) LookupEnv {
	return func(key string) (string, bool) {
		if key == "CLERK_SECRET_KEY" {
			value, exists := values[key]
			if exists {
				return value, true
			}
			return "sk_test_example", true
		}
		value, exists := values[key]
		return value, exists
	}
}

func TestLoadRequiresClerkSecretKey(t *testing.T) {
	t.Parallel()
	_, err := Load(lookup(map[string]string{
		"DATABASE_URL":     testDatabaseURL,
		"CLERK_SECRET_KEY": "",
	}))
	if err == nil || err.Error() != "CLERK_SECRET_KEY is required" {
		t.Fatalf("Load() error = %v, want required Clerk key error", err)
	}
}

func TestLoadUsesDefaultAddress(t *testing.T) {
	t.Parallel()

	appConfig, err := Load(lookup(map[string]string{"DATABASE_URL": testDatabaseURL}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if appConfig.APIAddress != DefaultAPIAddress {
		t.Fatalf("APIAddress = %q, want %q", appConfig.APIAddress, DefaultAPIAddress)
	}
	if appConfig.DatabaseURL != testDatabaseURL {
		t.Fatalf("DatabaseURL = %q, want configured URL", appConfig.DatabaseURL)
	}
	if !slices.Equal(appConfig.WebOrigins, []string{DefaultWebOrigin}) {
		t.Fatalf("WebOrigins = %q, want [%q]", appConfig.WebOrigins, DefaultWebOrigin)
	}
}

func TestLoadUsesConfiguredWebOrigin(t *testing.T) {
	t.Parallel()

	appConfig, err := Load(lookup(map[string]string{
		"DATABASE_URL":      testDatabaseURL,
		"SPROUT_WEB_ORIGIN": " https://sprout.example ",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if !slices.Equal(appConfig.WebOrigins, []string{"https://sprout.example"}) {
		t.Fatalf("WebOrigins = %q, want [https://sprout.example]", appConfig.WebOrigins)
	}
}

func TestLoadAcceptsSeveralWebOrigins(t *testing.T) {
	t.Parallel()

	appConfig, err := Load(lookup(map[string]string{
		"DATABASE_URL":      testDatabaseURL,
		"SPROUT_WEB_ORIGIN": "http://localhost:3000, http://localhost:3001,http://localhost:3000",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	want := []string{"http://localhost:3000", "http://localhost:3001"}
	if !slices.Equal(appConfig.WebOrigins, want) {
		t.Fatalf("WebOrigins = %q, want %q", appConfig.WebOrigins, want)
	}
}

func TestLoadRejectsAnInvalidOriginInTheList(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"http://localhost:3000,", "http://localhost:3000,*", "http://localhost:3000, http://localhost:3001/app"} {
		_, err := Load(lookup(map[string]string{
			"DATABASE_URL":      testDatabaseURL,
			"SPROUT_WEB_ORIGIN": value,
		}))
		if err == nil || !strings.Contains(err.Error(), "SPROUT_WEB_ORIGIN") {
			t.Fatalf("Load(%q) error = %v, want SPROUT_WEB_ORIGIN validation error", value, err)
		}
	}
}

func TestLoadRejectsInvalidWebOrigin(t *testing.T) {
	t.Parallel()

	_, err := Load(lookup(map[string]string{
		"DATABASE_URL":      testDatabaseURL,
		"SPROUT_WEB_ORIGIN": "http://localhost:3000/dashboard",
	}))
	if err == nil || !strings.Contains(err.Error(), "SPROUT_WEB_ORIGIN") {
		t.Fatalf("Load() error = %v, want SPROUT_WEB_ORIGIN validation error", err)
	}
}

func TestLoadUsesConfiguredAddress(t *testing.T) {
	t.Parallel()

	appConfig, err := Load(lookup(map[string]string{
		"SPROUT_API_ADDRESS": " 0.0.0.0:9090 ",
		"DATABASE_URL":       testDatabaseURL,
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if appConfig.APIAddress != "0.0.0.0:9090" {
		t.Fatalf("APIAddress = %q, want 0.0.0.0:9090", appConfig.APIAddress)
	}
}

func TestLoadRejectsInvalidAddress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		address string
	}{
		{name: "empty", address: ""},
		{name: "missing port", address: "localhost"},
		{name: "invalid port", address: "localhost:not-a-port"},
		{name: "zero port", address: "localhost:0"},
		{name: "port too large", address: "localhost:65536"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, err := Load(lookup(map[string]string{
				"SPROUT_API_ADDRESS": test.address,
				"DATABASE_URL":       testDatabaseURL,
			}))
			if err == nil {
				t.Fatal("Load() error = nil, want validation error")
			}
			if !strings.Contains(err.Error(), "SPROUT_API_ADDRESS") {
				t.Fatalf("Load() error = %q, want variable name", err)
			}
		})
	}
}

func TestLoadRequiresDatabaseURL(t *testing.T) {
	t.Parallel()

	_, err := Load(lookup(nil))
	if err == nil || err.Error() != "DATABASE_URL is required" {
		t.Fatalf("Load() error = %v, want required DATABASE_URL error", err)
	}
}

func TestLoadRejectsInvalidDatabaseURLWithoutExposingIt(t *testing.T) {
	t.Parallel()

	const invalidURL = "postgresql://sprout:sensitive-password@/missing-host"
	_, err := Load(lookup(map[string]string{"DATABASE_URL": invalidURL}))

	if err == nil {
		t.Fatal("Load() error = nil, want validation error")
	}
	if strings.Contains(err.Error(), "sensitive-password") {
		t.Fatalf("Load() error exposes password: %v", err)
	}
}

func TestLocalBuilds(t *testing.T) {
	t.Parallel()
	base := map[string]string{"DATABASE_URL": testDatabaseURL}
	with := func(extra map[string]string) map[string]string {
		values := map[string]string{}
		for key, value := range base {
			values[key] = value
		}
		for key, value := range extra {
			values[key] = value
		}
		return values
	}
	enabled := map[string]string{"SPROUT_ENABLE_LOCAL_BUILDS": "1", "SPROUT_SOURCE_DIR": "/private/tmp/sprout-sources", "SPROUT_ARTIFACT_DIR": "/private/tmp/sprout-artifacts"}

	off, err := Load(lookup(base))
	if err != nil || off.LocalBuilds.Enabled {
		t.Fatalf("builds enabled by default: %+v %v", off.LocalBuilds, err)
	}
	on, err := Load(lookup(with(enabled)))
	if err != nil || !on.LocalBuilds.Enabled || on.LocalBuilds.SourceDirectory != "/private/tmp/sprout-sources" {
		t.Fatalf("enabled builds: %+v %v", on.LocalBuilds, err)
	}
	if on.LocalBuilds.PackageCacheDirectory != "/private/tmp/packages" {
		t.Fatalf("default package cache %q, want packages beside the artifacts", on.LocalBuilds.PackageCacheDirectory)
	}
	if on.LocalBuilds.ContainerRuntime != "runc" {
		t.Fatalf("default container runtime %q, want runc", on.LocalBuilds.ContainerRuntime)
	}
	if on.LocalBuilds.AppNetwork != "open" {
		t.Fatalf("default app network %q, want open", on.LocalBuilds.AppNetwork)
	}
	webOnly := with(enabled)
	webOnly["SPROUT_APP_NETWORK"] = "web-only"
	if guarded, err := Load(lookup(webOnly)); err != nil || guarded.LocalBuilds.AppNetwork != "web-only" {
		t.Fatalf("web-only: %+v %v", guarded.LocalBuilds, err)
	}
	gvisor := with(enabled)
	gvisor["SPROUT_CONTAINER_RUNTIME"] = "runsc"
	if sandboxed, err := Load(lookup(gvisor)); err != nil || sandboxed.LocalBuilds.ContainerRuntime != "runsc" {
		t.Fatalf("gVisor: %+v %v", sandboxed.LocalBuilds, err)
	}
	if on.LocalBuilds.UseRunner {
		t.Fatal("work goes to a runner without being asked to")
	}
	remote := with(enabled)
	remote["SPROUT_RUN_ON"] = "runner"
	if handed, err := Load(lookup(remote)); err != nil || !handed.LocalBuilds.UseRunner {
		t.Fatalf("runner builds: %+v %v", handed.LocalBuilds, err)
	}
	custom, err := Load(lookup(with(map[string]string{"SPROUT_ENABLE_LOCAL_BUILDS": "1", "SPROUT_SOURCE_DIR": "/private/tmp/sprout-sources", "SPROUT_ARTIFACT_DIR": "/private/tmp/sprout-artifacts", "SPROUT_PACKAGE_CACHE_DIR": "/private/tmp/npm"})))
	if err != nil || custom.LocalBuilds.PackageCacheDirectory != "/private/tmp/npm" {
		t.Fatalf("custom package cache: %+v %v", custom.LocalBuilds, err)
	}
	for name, extra := range map[string]map[string]string{
		"ambiguous flag":         {"SPROUT_ENABLE_LOCAL_BUILDS": "true"},
		"public address":         with(map[string]string{"SPROUT_API_ADDRESS": "0.0.0.0:8080"}),
		"relative source":        {"SPROUT_SOURCE_DIR": "sources"},
		"missing artifacts":      {"SPROUT_ARTIFACT_DIR": ""},
		"same directory":         {"SPROUT_ARTIFACT_DIR": "/private/tmp/sprout-sources"},
		"relative package cache": {"SPROUT_PACKAGE_CACHE_DIR": "npm"},
		"package cache shared":   {"SPROUT_PACKAGE_CACHE_DIR": "/private/tmp/sprout-artifacts"},
		"unknown runtime":        {"SPROUT_CONTAINER_RUNTIME": "kata"},
		"unknown network":        {"SPROUT_APP_NETWORK": "closed"},
		"unknown place":          {"SPROUT_RUN_ON": "elsewhere"},
		"old builder setting":    {"SPROUT_BUILDER": "runner"},
	} {
		values := with(enabled)
		for key, value := range extra {
			values[key] = value
		}
		if _, err := Load(lookup(values)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAppsConfiguration(t *testing.T) {
	t.Parallel()

	apps, err := LoadApps(func(string) (string, bool) { return "", false })
	if err != nil || apps.Address != "127.0.0.1:8081" || apps.Domain != "localhost" {
		t.Fatalf("defaults = %+v (%v)", apps, err)
	}
	if got := apps.URL("acme", "shop"); got != "http://shop.acme.localhost:8081" {
		t.Fatalf("URL = %q", got)
	}
	for name, env := range map[string]map[string]string{
		"public address": {"SPROUT_APPS_ADDRESS": "0.0.0.0:8081"},
		"bad port":       {"SPROUT_APPS_ADDRESS": "127.0.0.1:0"},
		"bad domain":     {"SPROUT_APPS_DOMAIN": "-evil.com"},
		"path in domain": {"SPROUT_APPS_DOMAIN": "a/b"},
	} {
		lookup := func(key string) (string, bool) { value, ok := env[key]; return value, ok }
		if _, err := LoadApps(lookup); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	custom, err := LoadApps(func(key string) (string, bool) {
		return map[string]string{"SPROUT_APPS_ADDRESS": "localhost:80", "SPROUT_APPS_DOMAIN": "Apps.Test."}[key], true
	})
	if err != nil || custom.URL("w", "a") != "http://a.w.apps.test" {
		t.Fatalf("custom = %+v %q (%v)", custom, custom.URL("w", "a"), err)
	}
}
