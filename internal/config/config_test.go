package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validYAML = `
targets:
  - name: XE1
    address: 172.20.32.60:57400
    server_name: OSL-CORE1-XE1
    ca_file: /pki/ca.crt
    cert_file: /pki/gnmi-client.crt
    key_file: /pki/gnmi-client.key
    resource_attributes:
      device.site: OSL-CORE1
subscriptions:
  - name: mdt
    sample_interval: 30s
    paths:
      - /openconfig-interfaces:interfaces/interface/state
      - path: /system/state
        mode: on_change
otlp:
  endpoint: otel-collector.telemetry.svc.cluster.local:4317
  server_name: otel-collector.telemetry.svc.cluster.local
  ca_file: /pki/ca.crt
  cert_file: /pki/otel-client.crt
  key_file: /pki/otel-client.key
`

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadDefaultsAndOverrides(t *testing.T) {
	cfg, err := Load(writeTemp(t, validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HealthListen != "127.0.0.1:8080" {
		t.Fatalf("unexpected health listen %q", cfg.HealthListen)
	}
	if cfg.FlushInterval.D() != 2000000000 {
		t.Fatalf("unexpected flush interval %v", cfg.FlushInterval.D())
	}
	sub := cfg.Subscriptions[0]
	if sub.Paths[0].Mode != "sample" || sub.Paths[0].SampleInterval.D() != 30000000000 {
		t.Fatalf("path defaults not applied: %+v", sub.Paths[0])
	}
	if sub.Paths[1].Mode != "on_change" || sub.Paths[1].SampleInterval.D() != 0 {
		t.Fatalf("path override not honored: %+v", sub.Paths[1])
	}
	if got := cfg.SubscriptionsFor(cfg.Targets[0]); len(got) != 1 || got[0] != "mdt" {
		t.Fatalf("unexpected subscriptions %v", got)
	}
}

func TestRejectsMissingTLSMaterial(t *testing.T) {
	for _, field := range []string{"ca_file", "cert_file", "key_file", "server_name"} {
		bad := strings.Replace(validYAML, "\n    "+field+": OSL-CORE1-XE1", "", 1)
		if field == "server_name" {
			bad = strings.Replace(validYAML, "    server_name: OSL-CORE1-XE1\n", "", 1)
		} else {
			line := map[string]string{
				"ca_file":   "    ca_file: /pki/ca.crt\n",
				"cert_file": "    cert_file: /pki/gnmi-client.crt\n",
				"key_file":  "    key_file: /pki/gnmi-client.key\n",
			}[field]
			bad = strings.Replace(validYAML, line, "", 1)
		}
		if _, err := Load(writeTemp(t, bad)); err == nil {
			t.Fatalf("expected error when %s is missing", field)
		}
	}
}

func TestRejectsInsecureEncodingAndMode(t *testing.T) {
	bad := strings.Replace(validYAML, "    key_file: /pki/gnmi-client.key", "    key_file: /pki/gnmi-client.key\n    encoding: json", 1)
	if _, err := Load(writeTemp(t, bad)); err == nil {
		t.Fatal("expected error for unsupported encoding")
	}
	bad = strings.Replace(validYAML, "  - name: mdt", "  - name: mdt\n    mode: once", 1)
	if _, err := Load(writeTemp(t, bad)); err == nil {
		t.Fatal("expected error for non-stream mode")
	}
}

func TestRejectsUnknownField(t *testing.T) {
	bad := strings.Replace(validYAML, "    key_file: /pki/gnmi-client.key", "    key_file: /pki/gnmi-client.key\n    insecure: true", 1)
	if _, err := Load(writeTemp(t, bad)); err == nil {
		t.Fatal("expected error for unknown field insecure")
	}
}
