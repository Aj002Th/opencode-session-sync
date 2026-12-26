package server

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultAddr         = "127.0.0.1:8080"
	defaultPullInterval = 5 * time.Minute
)

// Config is the server YAML configuration.
type Config struct {
	Addr        string       `yaml:"addr"`
	DataDir     string       `yaml:"data_dir"`
	APIToken    string       `yaml:"api_token"`
	PullTargets []PullTarget `yaml:"pull_targets"`
}

// PullTarget is one OpenCode instance the server pulls sessions from.
type PullTarget struct {
	Name             string        `yaml:"name"`
	URL              string        `yaml:"url"`
	MachineID        string        `yaml:"machine_id"`
	OpencodePassword string        `yaml:"opencode_password"`
	Interval         time.Duration `yaml:"interval"`
}

// Duration is a time.Duration that decodes YAML scalar strings such as "5m"
// with time.ParseDuration.
type Duration time.Duration

// UnmarshalYAML parses a duration string. An empty scalar yields zero.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar string, got %s", value.Tag)
	}
	s := strings.TrimSpace(value.Value)
	if s == "" {
		*d = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	if parsed < 0 {
		return fmt.Errorf("duration %q must not be negative", value.Value)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML encodes the duration in time.ParseDuration format.
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// Duration returns the wrapped time.Duration.
func (d Duration) Duration() time.Duration {
	return time.Duration(d)
}

type rawPullTarget struct {
	Name             string   `yaml:"name"`
	URL              string   `yaml:"url"`
	MachineID        string   `yaml:"machine_id"`
	OpencodePassword string   `yaml:"opencode_password"`
	Interval         Duration `yaml:"interval"`
}

// UnmarshalYAML decodes a pull target and applies the default interval when
// none is configured.
func (t *PullTarget) UnmarshalYAML(value *yaml.Node) error {
	var raw rawPullTarget
	if err := value.Decode(&raw); err != nil {
		return err
	}
	t.Name = raw.Name
	t.URL = raw.URL
	t.MachineID = raw.MachineID
	t.OpencodePassword = raw.OpencodePassword
	t.Interval = time.Duration(raw.Interval)
	if t.Interval == 0 {
		t.Interval = defaultPullInterval
	}
	return nil
}

// LoadConfig reads and parses the server YAML configuration, applying defaults.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	return normalizeConfig(cfg), nil
}

func normalizeConfig(cfg Config) Config {
	if strings.TrimSpace(cfg.Addr) == "" {
		cfg.Addr = defaultAddr
	}
	for i := range cfg.PullTargets {
		if cfg.PullTargets[i].Interval <= 0 {
			cfg.PullTargets[i].Interval = defaultPullInterval
		}
	}
	return cfg
}
