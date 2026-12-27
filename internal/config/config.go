package config

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const CurrentApiVersion = "autotunnel/v1"

type Config struct {
	ApiVersion       string     `yaml:"apiVersion"`
	Verbose          bool       `yaml:"verbose"`
	AutoReloadConfig *bool      `yaml:"auto_reload_config"` // nil = true (default)
	ExecPath         []string   `yaml:"exec_path"`          // Additional PATH entries for exec credential plugins
	HTTP             HTTPConfig `yaml:"http"`
	TCP              TCPConfig  `yaml:"tcp"`
}

func LoadConfig(path string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	warnUnknownKeys(path, data)

	cfg.HTTP.K8s.ResolvedKubeconfigs = resolveKubeconfigs(cfg.HTTP.K8s.Kubeconfig)

	if cfg.TCP.K8s.Kubeconfig != "" {
		cfg.TCP.K8s.ResolvedKubeconfigs = resolveKubeconfigs(cfg.TCP.K8s.Kubeconfig)
	} else {
		cfg.TCP.K8s.ResolvedKubeconfigs = cfg.HTTP.K8s.ResolvedKubeconfigs
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	lowercaseHostnames(cfg.HTTP.K8s.Routes)
	normalizeSchemes(cfg.HTTP.K8s.Routes)

	return cfg, nil
}

// lowercaseHostnames puts the route keys in lowercase, which is how browsers send hostnames.
func lowercaseHostnames(routes map[string]K8sRouteConfig) {
	for _, hostname := range slices.Sorted(maps.Keys(routes)) { // sorted, so that the same one is kept on every load
		lower := strings.ToLower(hostname)
		if lower == hostname {
			continue
		}
		if _, exists := routes[lower]; exists {
			log.Printf("Warning: ignoring route %q, there is another one for %q and hostnames are case-insensitive", hostname, lower)
		} else {
			routes[lower] = routes[hostname]
		}
		delete(routes, hostname)
	}
}

// normalizeSchemes puts the route schemes in lowercase and logs unknown ones. They are not errors, as
// a route that is only used through TLS passthrough works with any scheme.
func normalizeSchemes(routes map[string]K8sRouteConfig) {
	for hostname, route := range routes {
		route.Scheme = strings.ToLower(route.Scheme)
		routes[hostname] = route
		if route.Scheme != "" && route.Scheme != "http" && route.Scheme != "https" {
			log.Printf("Warning: route %q has an unknown scheme %q, http:// requests to it will fail (use \"http\" or \"https\")", hostname, route.Scheme)
		}
	}
}

// warnUnknownKeys logs keys that no field takes, typos most likely. They are not errors, so that
// a config with extra keys, or written for a newer version, keeps loading.
func warnUnknownKeys(path string, data []byte) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var typeErr *yaml.TypeError
	if err := dec.Decode(DefaultConfig()); errors.As(err, &typeErr) {
		for _, msg := range typeErr.Errors {
			log.Printf("Warning: ignoring unknown key in %s: %s", path, msg)
		}
	}
}

// resolveKubeconfigs supports: explicit paths, $KUBECONFIG, or default ~/.kube/config
func resolveKubeconfigs(configValue string) []string {
	var pathStr string

	if configValue != "" {
		pathStr = configValue
	} else if envValue := os.Getenv("KUBECONFIG"); envValue != "" {
		pathStr = envValue
	} else {
		home, _ := os.UserHomeDir()
		return []string{filepath.Join(home, ".kube", "config")}
	}

	paths := filepath.SplitList(pathStr)

	resolved := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		resolved = append(resolved, expandTilde(p))
	}

	return resolved
}
