# meridianciscomdt

`meridianciscomdt` is a Cisco model-driven telemetry (MDT) gateway that uses
**gNMI dial-in** (client-initiated, the router is the gNMI server) and streams
every MDT-obtainable datum to OpenTelemetry (OTLP/gRPC).

It is built on the [`openconfig/gnmic`](https://github.com/openconfig/gnmic)
Go library (`github.com/openconfig/gnmic/pkg/api`) for target creation,
TLS/mTLS dialing and subscription handling, and on the OTLP protobuf/gRPC
libraries for export.

## Status (2026-12-23)

- **Live against all 37 IOS-XR lab routers**: the gateway is deployed in the
  lab k3s cluster (`telemetry` namespace, `mdt-gateway` Helm release revision
  2) and streams gNMI dial-in from the 36 P/PE XRd routers plus the dedicated
  `OSL-CORE1-XR1` over mTLS (per-router cert, cert-only CN `gnmi-client`
  mapped to a local XR user per device; TLS 1.2/1.3 ECDHE+AEAD) to the real
  OpenTelemetry collector over mTLS OTLP. Live: 37/37 subscriptions in sync
  (gNMI 0.10.0, 1179 models), stats at ~60s: 2144 notifications / 18004 points
  / 37 syncs / 3 OTLP batches, 0 errors / 0 dropped; collector debug exporter
  logs 37 resource metrics / 9002 metrics / 9002 data points per 30 s batch;
  pod ~21-41m CPU / ~28 MiB RAM. See
  `srv6course/docs/evidence/mdt-gateway-all-xrd-verification.out` and
  `srv6course/docs/mdt-gateway.md`.
- **IOS-XE gNMI target still blocked**: the available c8000v 17.10.01a,
  CSR1000v 17.03.02/17.3.5 and IOL images have no `gnxi`/`gnmib` gNMI
  implementation and no Catalyst 9000v image is available. Supply a
  gNMI-capable IOS-XE image (c8000v 17.14+ or cat9kv/C9300) to add IOS-XE as
  a second target (`provision_mdt_gnmi.py` + a target block in
  `config.yaml`).
- Unit tests pass; the gateway was also verified against a local mTLS gNMI
  test server (hundreds of points, 0 errors/dropped; TLS 1.3 and TLS 1.2
  ECDHE-AES-GCM accepted, missing client cert rejected, TLS 1.1 unavailable).

## Design

```
 37 IOS-XR XRd routers                     meridianciscomdt (in k3s)         otel-collector (k3s)
  gRPC server GNMI :57400  <--mTLS--     per-target STREAM subscription  --mTLS OTLP/gRPC-->  telemetry ns
  lab-CA server cert, cert-only auth,     translate every gNMI leaf to        otel-collector:4317
  inbound ACL (gNMI from 172.20.32.1)     OTLP metric (gauge/sum/string)      (client cert verified)
```

- **Transport**: TLS only. Both the gNMI client and the OTLP client verify the
  server against the lab CA (`ca_file`), verify the hostname (`server_name`),
  present a client certificate (`cert_file`/`key_file`), and pin TLS 1.2/1.3
  with ECDHE+AEAD suites only (`internal/tlsutil`). There is no insecure or
  skip-verify option in the config schema; `KnownFields(true)` rejects unknown
  keys such as `insecure: true`.
- **No secrets in Git**: certificate paths and optional AAA credential file
  paths are configuration; the material is mounted from out-of-band Kubernetes
  Secrets (provisioned by the lab's `provision_secrets.py`) or host-only PKI.
- **Subscriptions**: one STREAM `SubscribeRequest` (IOS-XE 17.10 has a bug
  where multiple concurrent subscription streams may be dropped; fixed in
  17.12.2+). Each path can override `mode` (`sample`, `on_change`,
  `target_defined`) and `sample_interval`.
- **Translation**: every gNMI notification update becomes OTLP metrics.
  Numeric values become gauges, counter-like paths become cumulative monotonic
  sums, booleans become 0/1 gauges, and string/bytes values become a gauge
  with `value=<string>` as an attribute so no data is discarded. Path list keys
  (e.g. `interface.name=GigabitEthernet1`) become datapoint attributes, and
  array entries carry `array_index`.
- **Resource attributes**: `service.name=meridianciscomdt`, `device.name`,
  `device.address`, plus any `resource_attributes` configured per target
  (e.g. `device.site`, `device.platform`, `device.os`).
- **No inbound listener**: the only HTTP listener is `127.0.0.1:8080`
  (`/healthz`, `/stats`) inside the pod for exec probes; the container runs
  non-root with a read-only root filesystem and all capabilities dropped.

## Configuration

See [`config/meridianciscomdt.yaml`](config/meridianciscomdt.yaml). Minimal
structure:

```yaml
targets:
  - name: OSL-CORE1-XR1
    address: 172.20.32.61:57400
    server_name: OSL-CORE1-XR1
    ca_file: /etc/meridianciscomdt/pki/ca.crt
    cert_file: /etc/meridianciscomdt/pki/gnmi-client.crt
    key_file: /etc/meridianciscomdt/pki/gnmi-client.key
    resource_attributes:
      device.site: OSL-CORE1
      device.platform: XRd
subscriptions:
  - name: mdt
    mode: stream
    sample_interval: 30s
    paths:
      - /openconfig-interfaces:interfaces/interface/state
      - /openconfig-system:system/state
otlp:
  endpoint: otel-collector.telemetry.svc.cluster.local:4317
  server_name: otel-collector.telemetry.svc.cluster.local
  ca_file: /etc/meridianciscomdt/pki/ca.crt
  cert_file: /etc/meridianciscomdt/pki/otel-client.crt
  key_file: /etc/meridianciscomdt/pki/otel-client.key
```

## Build and test

Requires Go 1.25+ (the lab builds with `go1.26.12`):

```bash
go test ./...
go build -o bin/meridianciscomdt ./cmd/meridianciscomdt
docker build -t meridianciscomdt:0.1.0 .
```

The image is deployed as a single-replica Deployment in the `telemetry`
namespace by the `mdtgateway` Helm chart in the separate `srv6course`
repository (`infra/k8s/mdtgateway`). The lab's `provision_mdt_gnmi.py` script
issues the IOS-XE server certificate from the lab CA, imports it into the
router's `GNMI_TRUST` trustpoint, enables the hardened gNMI server, and the
lab's `provision_secrets.py` provisions the `mdt-gateway-tls` Kubernetes
Secret with the client certificates.

## Verification

`-healthcheck` probes the loopback health endpoint; `curl 127.0.0.1:8080/stats`
inside the pod (or via `kubectl exec`) returns gNMI/OTLP counters. The lab
runbook in `srv6course/docs/mdt-gateway.md` records end-to-end checks: TLS
version/cipher on port 57400, rejection of plaintext/wrong client
certificates, ACL enforcement, subscription sync, and metrics visible in the
OpenTelemetry collector.
