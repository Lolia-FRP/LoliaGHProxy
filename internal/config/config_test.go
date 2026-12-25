package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func loadYAML(t *testing.T, data string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestExampleMatchesDefaults(t *testing.T) {
	cfg, err := Load("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg, Defaults()) {
		t.Errorf("example settings differ from defaults: %+v", cfg)
	}
}

func TestPartialConfig(t *testing.T) {
	t.Setenv("GH_READ_TOKEN", "not-a-variable-name")
	cfg, err := loadYAML(t, `
server:
  listen: "[::1]:9090"
github:
  token_env: GH_READ_TOKEN
  whitelist: ["Example-*/.github", "*/SDK_*"]
cache:
  enabled: false
  max_size: 4 MiB
  max_file_size: 8mb
  memory_size: 900000
  cleanup_interval: 1m30s
  stale_if_error: 0s
upstream:
  max_concurrent: 3
  connect_timeout: 500ms
`)
	if err != nil {
		t.Fatal(err)
	}
	want := Defaults()
	want.Server.Listen = "[::1]:9090"
	want.GitHub.TokenEnv = "GH_READ_TOKEN"
	want.GitHub.Whitelist = []string{"Example-*/.github", "*/SDK_*"}
	want.Cache.Enabled = false
	want.Cache.MaxSize = 4 << 20
	want.Cache.MaxFileSize = 8 << 20
	want.Cache.MemorySize = 900000
	want.Cache.CleanupInterval = 90 * time.Second
	want.Cache.StaleIfError = 0
	want.Upstream.MaxConcurrent = 3
	want.Upstream.ConnectTimeout = 500 * time.Millisecond
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got %+v, want %+v", cfg, want)
	}
}

func TestSOCKS5Config(t *testing.T) {
	cfg, err := loadYAML(t, `upstream: {socks5_proxy: "socks5://user:p%40ss@[::1]:1080"}`)
	if err != nil {
		t.Fatal(err)
	}
	u := cfg.Upstream.SOCKS5Proxy
	if u == nil || u.Host != "[::1]:1080" || u.User.Username() != "user" {
		t.Fatal("missing SOCKS5 address or username")
	}
	if password, _ := u.User.Password(); password != "p@ss" {
		t.Fatal("percent-encoded password not decoded")
	}
	for _, value := range []string{
		"http://localhost:1080", "socks5://:1080", "socks5://localhost", "socks5://localhost:65536",
		"socks5://localhost:0", "socks5://localhost:1080/path", "socks5://localhost:1080?x",
		"socks5://user@localhost:1080", "socks5://user:secret@localhost:bad", "socks5://:secret@localhost:1080",
	} {
		_, err := loadYAML(t, `upstream: {socks5_proxy: "`+value+`"}`)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected a redacted proxy configuration error, got %v", err)
		}
	}
}

func TestExplicitlyDisableGitHubAccess(t *testing.T) {
	cfg, err := loadYAML(t, `github: {token_env: "", whitelist: []}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GitHub.TokenEnv != "" || len(cfg.GitHub.Whitelist) != 0 {
		t.Fatalf("restored defaults despite explicit empty values: %+v", cfg.GitHub)
	}
}

func TestRejectUnsafeOrInvalidConfig(t *testing.T) {
	for _, data := range []string{
		"", "null", "github:", "github: {whitelist: null}", "github: {whitelist: [null]}",
		"github: {token_env: null}", "github: {token_env: 'TOKEN=value'}", "github: {token_env: false}",
		"github: {white_list: []}", "githbu: {whitelist: []}",
		"github: {whitelist: []}\n---\ngithub: {whitelist: ['*/*']}",
		"github: {whitelist: [], whitelist: ['*/*']}",
		"github: {whitelist: ['*']}", "github: {whitelist: ['owner/a/b']}",
		"github: {whitelist: ['../repo']}", "github: {whitelist: ['a/..']}",
		"github: {whitelist: ['a/[xy]']}", "github: {whitelist: ['a?/repo']}",
		"github: {whitelist: ['а/repo']}", // Cyrillic 'а' is not an ASCII owner.
		"server: {listen: '0.0.0.0:99999'}", "server: {redirect: '//example.org'}",
		"server: {redirect: 'https://user:password@example.org'}",
		"cache: {directory: ''}", "cache: {max_size: '4PB'}", "cache: {memory_size: '0B'}",
		"cache: {max_size: 8388608TB}", "cache: {max_file_size: -1}",
		"cache: {cleanup_interval: 0s}", "cache: {stale_if_error: -1s}",
		"cache: {latest_ttl: 3d}", "cache: {api_ttl: 0s}", "cache: {release_ttl: -1h}",
		"upstream: {max_concurrent: 0}", "upstream: {max_concurrent: 1.5}",
		"upstream: {response_header_timeout: -1s}", "upstream: {idle_timeout: 0s}",
	} {
		if _, err := loadYAML(t, data); err == nil {
			t.Errorf("accepted invalid configuration %q", data)
		}
	}
}

func TestInvalidValueNotLogged(t *testing.T) {
	_, err := loadYAML(t, `github: {token_env: [secret]}`)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("expected error without configuration value, got %v", err)
	}
}
