// Package config loads and validates the meridianciscomdt gateway config.
package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration accepts Go duration strings such as "30s" in YAML.
type Duration time.Duration

// UnmarshalYAML parses a duration string or a raw nanosecond integer.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err == nil {
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	var ns int64
	if err := node.Decode(&ns); err != nil {
		return fmt.Errorf("duration must be a string like \"30s\" or nanoseconds: %w", err)
	}
	*d = Duration(ns)
	return nil
}

// D returns the duration as time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Config is the root configuration document.
type Config struct {
	Targets       []TargetConfig       `yaml:"targets"`
	Subscriptions []SubscriptionConfig `yaml:"subscriptions"`
	OTLP          OTLPConfig           `yaml:"otlp"`
	HealthListen  string               `yaml:"health_listen,omitempty"`
	FlushInterval Duration             `yaml:"flush_interval,omitempty"`
}

// TargetConfig describes one gNMI dial-in target.
type TargetConfig struct {
	Name               string            `yaml:"name"`
	Address            string            `yaml:"address"`
	ServerName         string            `yaml:"server_name"`
	CAFile             string            `yaml:"ca_file"`
	CertFile           string            `yaml:"cert_file"`
	KeyFile            string            `yaml:"key_file"`
	UsernameFile       string            `yaml:"username_file,omitempty"`
	PasswordFile       string            `yaml:"password_file,omitempty"`
	Timeout            Duration          `yaml:"timeout,omitempty"`
	RetryInterval      Duration          `yaml:"retry_interval,omitempty"`
	Encoding           string            `yaml:"encoding,omitempty"`
	ResourceAttributes map[string]string `yaml:"resource_attributes,omitempty"`
	Subscriptions      []string          `yaml:"subscriptions,omitempty"`
}

// PathConfig is a single gNMI subscription path with optional per-path overrides.
type PathConfig struct {
	Path              string   `yaml:"path"`
	Mode              string   `yaml:"mode,omitempty"`
	SampleInterval    Duration `yaml:"sample_interval,omitempty"`
	HeartbeatInterval Duration `yaml:"heartbeat_interval,omitempty"`
	SuppressRedundant bool     `yaml:"suppress_redundant,omitempty"`
}

// UnmarshalYAML lets a path be written either as a plain string ("/a/b") or
// as a mapping with mode/interval settings.
func (p *PathConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		p.Path = s
		return nil
	}
	type raw PathConfig
	var r raw
	if err := node.Decode(&r); err != nil {
		return err
	}
	*p = PathConfig(r)
	return nil
}

// SubscriptionConfig is one gNMI SubscriptionList.
type SubscriptionConfig struct {
	Name              string       `yaml:"name"`
	Mode              string       `yaml:"mode,omitempty"` // STREAM list mode only "stream" is accepted
	SampleInterval    Duration     `yaml:"sample_interval,omitempty"`
	HeartbeatInterval Duration     `yaml:"heartbeat_interval,omitempty"`
	ModeDefault       string       `yaml:"subscription_mode,omitempty"` // sample|on_change|target_defined
	Paths             []PathConfig `yaml:"paths"`
}

// OTLPConfig configures the OTLP/gRPC metrics exporter (mTLS only).
type OTLPConfig struct {
	Endpoint   string   `yaml:"endpoint"`
	ServerName string   `yaml:"server_name"`
	CAFile     string   `yaml:"ca_file"`
	CertFile   string   `yaml:"cert_file"`
	KeyFile    string   `yaml:"key_file"`
	Timeout    Duration `yaml:"timeout,omitempty"`
	BatchSize  int      `yaml:"batch_size,omitempty"`
}

// Load reads a YAML config file, applies defaults and validates it.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(newStrictReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ApplyDefaults fills optional fields with safe defaults.
func (c *Config) ApplyDefaults() {
	if c.HealthListen == "" {
		c.HealthListen = "127.0.0.1:8080"
	}
	if c.FlushInterval.D() == 0 {
		c.FlushInterval = Duration(2 * time.Second)
	}
	if c.OTLP.Timeout.D() == 0 {
		c.OTLP.Timeout = Duration(10 * time.Second)
	}
	if c.OTLP.BatchSize <= 0 {
		c.OTLP.BatchSize = 5000
	}
	for i := range c.Targets {
		t := &c.Targets[i]
		if t.Timeout.D() == 0 {
			t.Timeout = Duration(10 * time.Second)
		}
		if t.RetryInterval.D() == 0 {
			t.RetryInterval = Duration(5 * time.Second)
		}
		if t.Encoding == "" {
			t.Encoding = "json_ietf"
		}
		if t.ResourceAttributes == nil {
			t.ResourceAttributes = map[string]string{}
		}
	}
	for i := range c.Subscriptions {
		s := &c.Subscriptions[i]
		if s.Mode == "" {
			s.Mode = "stream"
		}
		if s.ModeDefault == "" {
			s.ModeDefault = "sample"
		}
		if s.SampleInterval.D() == 0 {
			s.SampleInterval = Duration(30 * time.Second)
		}
		for j := range s.Paths {
			p := &s.Paths[j]
			if p.Mode == "" {
				p.Mode = s.ModeDefault
			}
			if p.Mode == "sample" && p.SampleInterval.D() == 0 {
				p.SampleInterval = s.SampleInterval
			}
			if p.HeartbeatInterval.D() == 0 && p.Mode == "on_change" && s.HeartbeatInterval.D() > 0 {
				p.HeartbeatInterval = s.HeartbeatInterval
			}
		}
	}
}

// Validate enforces the gateway's encryption-first policy.
func (c *Config) Validate() error {
	if len(c.Targets) == 0 {
		return fmt.Errorf("at least one target is required")
	}
	if len(c.Subscriptions) == 0 {
		return fmt.Errorf("at least one subscription is required")
	}
	subNames := map[string]bool{}
	for _, s := range c.Subscriptions {
		if s.Name == "" {
			return fmt.Errorf("subscription name is required")
		}
		if subNames[s.Name] {
			return fmt.Errorf("duplicate subscription %q", s.Name)
		}
		subNames[s.Name] = true
		if s.Mode != "stream" {
			return fmt.Errorf("subscription %q: only stream subscriptions are supported (got %q)", s.Name, s.Mode)
		}
		if len(s.Paths) == 0 {
			return fmt.Errorf("subscription %q has no paths", s.Name)
		}
		for i, p := range s.Paths {
			if p.Path == "" {
				return fmt.Errorf("subscription %q path %d is empty", s.Name, i)
			}
			switch p.Mode {
			case "sample", "on_change", "target_defined":
			default:
				return fmt.Errorf("subscription %q path %q: invalid mode %q", s.Name, p.Path, p.Mode)
			}
			if p.Mode == "sample" && p.SampleInterval.D() <= 0 {
				return fmt.Errorf("subscription %q path %q: sample mode needs sample_interval", s.Name, p.Path)
			}
		}
	}
	targetNames := map[string]bool{}
	for _, t := range c.Targets {
		if t.Name == "" {
			return fmt.Errorf("target name is required")
		}
		if targetNames[t.Name] {
			return fmt.Errorf("duplicate target %q", t.Name)
		}
		targetNames[t.Name] = true
		if t.Address == "" {
			return fmt.Errorf("target %q: address is required", t.Name)
		}
		// Encryption is mandatory: there is no insecure or skip-verify mode.
		if t.ServerName == "" {
			return fmt.Errorf("target %q: server_name is required for TLS hostname verification", t.Name)
		}
		for label, file := range map[string]string{
			"ca_file": t.CAFile, "cert_file": t.CertFile, "key_file": t.KeyFile,
		} {
			if file == "" {
				return fmt.Errorf("target %q: %s is required (TLS with client certificate)", t.Name, label)
			}
		}
		if (t.UsernameFile == "") != (t.PasswordFile == "") {
			return fmt.Errorf("target %q: username_file and password_file must be set together", t.Name)
		}
		switch t.Encoding {
		case "json_ietf":
		default:
			return fmt.Errorf("target %q: encoding %q is not supported; use json_ietf", t.Name, t.Encoding)
		}
		if len(t.Subscriptions) == 0 {
			continue
		}
		for _, name := range t.Subscriptions {
			if !subNames[name] {
				return fmt.Errorf("target %q references unknown subscription %q", t.Name, name)
			}
		}
	}
	if c.OTLP.Endpoint == "" || c.OTLP.ServerName == "" ||
		c.OTLP.CAFile == "" || c.OTLP.CertFile == "" || c.OTLP.KeyFile == "" {
		return fmt.Errorf("otlp: endpoint, server_name, ca_file, cert_file and key_file are required")
	}
	if c.OTLP.Timeout.D() <= 0 {
		return fmt.Errorf("otlp: timeout must be positive")
	}
	if c.OTLP.BatchSize <= 0 {
		return fmt.Errorf("otlp: batch_size must be positive")
	}
	return nil
}

// SubscriptionNamesFor returns the subscription names a target should run.
func (c *Config) SubscriptionsFor(t TargetConfig) []string {
	if len(t.Subscriptions) > 0 {
		return t.Subscriptions
	}
	out := make([]string, 0, len(c.Subscriptions))
	for _, s := range c.Subscriptions {
		out = append(out, s.Name)
	}
	return out
}

// FindSubscription returns the named subscription.
func (c *Config) FindSubscription(name string) (*SubscriptionConfig, bool) {
	for i := range c.Subscriptions {
		if c.Subscriptions[i].Name == name {
			return &c.Subscriptions[i], true
		}
	}
	return nil, false
}
