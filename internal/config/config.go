// Package config loads and validates proxy settings.
package config

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Server   Server
	GitHub   GitHub
	Cache    Cache
	Upstream Upstream
}

type Server struct {
	Listen, Redirect string
}

type GitHub struct {
	TokenEnv  string
	Whitelist []string
}

type Cache struct {
	Enabled                          bool
	Directory                        string
	MaxSize, MaxFileSize, MemorySize int64
	ReleaseTTL, LatestTTL, APITTL    time.Duration
	CleanupInterval, StaleIfError    time.Duration
}

type Upstream struct {
	SOCKS5Proxy                                        *url.URL
	MaxConcurrent                                      int
	ConnectTimeout, ResponseHeaderTimeout, IdleTimeout time.Duration
}

func Defaults() Config {
	return Config{
		Server: Server{Listen: "0.0.0.0:8080", Redirect: "https://lolia.link"},
		GitHub: GitHub{TokenEnv: "GITHUB_TOKEN", Whitelist: []string{}},
		Cache: Cache{
			Enabled: true, Directory: "/var/cache/loliaghproxy",
			MaxSize: 50 << 30, MaxFileSize: 5 << 30, MemorySize: 64 << 20,
			ReleaseTTL: 720 * time.Hour, LatestTTL: time.Minute, APITTL: time.Minute,
			CleanupInterval: 10 * time.Minute, StaleIfError: 24 * time.Hour,
		},
		Upstream: Upstream{
			MaxConcurrent: 16, ConnectTimeout: 10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second,
		},
	}
}

func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()

	// Decoding directly into a struct would silently keep defaults for null
	// scalars and sections, including github.token_env and github itself.
	var sections map[string]map[string]yaml.Node
	dec := yaml.NewDecoder(f)
	if err := dec.Decode(&sections); err != nil || sections == nil {
		return Config{}, fmt.Errorf("%s: expected a YAML mapping with unique section and option names", path)
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		return Config{}, fmt.Errorf("%s: expected exactly one YAML document", path)
	}
	cfg := Defaults()
	if err := cfg.apply(sections); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func (c *Config) apply(sections map[string]map[string]yaml.Node) error {
	var socks5 string
	fields := map[string]map[string]any{
		"server": {"listen": &c.Server.Listen, "redirect": &c.Server.Redirect},
		"github": {"token_env": &c.GitHub.TokenEnv, "whitelist": &c.GitHub.Whitelist},
		"cache": {
			"enabled": &c.Cache.Enabled, "directory": &c.Cache.Directory,
			"max_size": (*size)(&c.Cache.MaxSize), "max_file_size": (*size)(&c.Cache.MaxFileSize),
			"memory_size": (*size)(&c.Cache.MemorySize), "release_ttl": &c.Cache.ReleaseTTL,
			"latest_ttl": &c.Cache.LatestTTL, "api_ttl": &c.Cache.APITTL,
			"cleanup_interval": &c.Cache.CleanupInterval, "stale_if_error": &c.Cache.StaleIfError,
		},
		"upstream": {
			"socks5_proxy":   &socks5,
			"max_concurrent": &c.Upstream.MaxConcurrent, "connect_timeout": &c.Upstream.ConnectTimeout,
			"response_header_timeout": &c.Upstream.ResponseHeaderTimeout, "idle_timeout": &c.Upstream.IdleTimeout,
		},
	}
	for name, section := range sections {
		options, ok := fields[name]
		if !ok || section == nil {
			return fmt.Errorf("unknown or empty section %s", name)
		}
		for key, value := range section {
			dst, ok := options[key]
			if !ok {
				return fmt.Errorf("line %d: unknown option %s.%s", value.Line, name, key)
			}
			// Do not include user-supplied values in startup logs.
			if !validType(&value, dst) || value.Decode(dst) != nil {
				return fmt.Errorf("line %d: invalid value for %s.%s", value.Line, name, key)
			}
		}
	}
	if socks5 != "" {
		u, err := url.Parse(socks5)
		if err != nil || u.Scheme != "socks5" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") || strings.ContainsAny(socks5, "?#") {
			return errors.New("upstream.socks5_proxy must be socks5://[user:password@]host:port")
		}
		port, err := strconv.ParseUint(u.Port(), 10, 16)
		if err != nil || port == 0 {
			return errors.New("invalid upstream.socks5_proxy port")
		}
		if u.User != nil {
			password, _ := u.User.Password()
			if len(u.User.Username()) == 0 || len(u.User.Username()) > 255 || len(password) == 0 || len(password) > 255 {
				return errors.New("upstream.socks5_proxy username and password must each be 1–255 bytes")
			}
		}
		c.Upstream.SOCKS5Proxy = u
	}
	return c.validate()
}

// YAML otherwise accepts numbers as strings, truncates floats to ints and
// silently discards null entries when decoding a list of strings.
func validType(n *yaml.Node, dst any) bool {
	switch dst.(type) {
	case *bool:
		return n.ShortTag() == "!!bool"
	case *int:
		return n.ShortTag() == "!!int"
	case *size:
		return n.ShortTag() == "!!int" || n.ShortTag() == "!!str"
	case *[]string:
		if n.Kind != yaml.SequenceNode {
			return false
		}
		for _, item := range n.Content {
			if item.ShortTag() != "!!str" {
				return false
			}
		}
		return true
	default:
		return n.ShortTag() == "!!str"
	}
}

var (
	envName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	patternPart = regexp.MustCompile(`^[A-Za-z0-9_.*-]+$`)
)

func (c *Config) validate() error {
	host, port, err := net.SplitHostPort(c.Server.Listen)
	if err != nil || strings.ContainsAny(host, "/ \t\r\n") {
		return errors.New("server.listen must be host:port")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("invalid server.listen port")
	}
	u, err := url.Parse(c.Server.Redirect)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
		return errors.New("server.redirect must be an absolute HTTP(S) URL without credentials")
	}
	if c.GitHub.TokenEnv != "" && !envName.MatchString(c.GitHub.TokenEnv) {
		return errors.New("github.token_env must be an environment variable name")
	}
	for i, pattern := range c.GitHub.Whitelist {
		owner, repo, _ := strings.Cut(pattern, "/")
		for _, part := range [...]string{owner, repo} {
			if part == "." || part == ".." || !patternPart.MatchString(part) {
				return fmt.Errorf("github.whitelist[%d] must be an owner/repo pattern with only '*' wildcards", i)
			}
		}
	}
	cache := &c.Cache
	if strings.TrimSpace(cache.Directory) == "" || strings.ContainsRune(cache.Directory, 0) {
		return errors.New("invalid cache.directory")
	}
	if cache.ReleaseTTL <= 0 || cache.LatestTTL <= 0 || cache.APITTL <= 0 || cache.CleanupInterval <= 0 || cache.StaleIfError < 0 {
		return errors.New("cache TTLs and cleanup_interval must be positive; stale_if_error must be nonnegative")
	}
	up := &c.Upstream
	if up.MaxConcurrent <= 0 || up.MaxConcurrent > math.MaxInt/2 {
		return errors.New("invalid upstream.max_concurrent")
	}
	if up.ConnectTimeout <= 0 || up.ResponseHeaderTimeout <= 0 || up.IdleTimeout <= 0 {
		return errors.New("upstream timeouts must be positive")
	}
	return nil
}

type size int64

func (s *size) UnmarshalText(text []byte) error {
	value := strings.TrimSpace(string(text))
	suffix := strings.TrimLeft(value, "0123456789")
	n, err := strconv.ParseInt(value[:len(value)-len(suffix)], 10, 64)
	var unit int64
	switch strings.ToUpper(strings.TrimSpace(suffix)) {
	case "", "B":
		unit = 1
	case "KB", "KIB":
		unit = 1 << 10
	case "MB", "MIB":
		unit = 1 << 20
	case "GB", "GIB":
		unit = 1 << 30
	case "TB", "TIB":
		unit = 1 << 40
	default:
		return errors.New("unsupported size unit")
	}
	if err != nil || n <= 0 || n > math.MaxInt64/unit {
		return errors.New("invalid size")
	}
	*s = size(n * unit)
	return nil
}
