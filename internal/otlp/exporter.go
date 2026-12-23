// Package otlp exports translated gNMI telemetry to an OTLP/gRPC collector
// over mutual TLS. Plaintext and skip-verify connections are not supported.
package otlp

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"

	"github.com/darrenstarr/meridianciscomdt/internal/tlsutil"
)

// Config is the exporter configuration.
type Config struct {
	Endpoint   string
	ServerName string
	CAFile     string
	CertFile   string
	KeyFile    string
	Timeout    time.Duration
	BatchSize  int
	Flush      time.Duration
}

// Stats reports exporter counters.
type Stats struct {
	Batches atomic.Uint64
	Points  atomic.Uint64
	Errors  atomic.Uint64
	Dropped atomic.Uint64
}

// Exporter batches ResourceMetrics and exports them over OTLP/gRPC.
type Exporter struct {
	cfg    Config
	log    *slog.Logger
	conn   *grpc.ClientConn
	client colmetricspb.MetricsServiceClient
	stats  Stats

	mu      sync.Mutex
	pending map[string]*metricspb.ResourceMetrics
	points  int
}

// New dials the collector with mTLS and returns an exporter.
func New(ctx context.Context, cfg Config, log *slog.Logger) (*Exporter, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 5000
	}
	if cfg.Flush <= 0 {
		cfg.Flush = 2 * time.Second
	}
	tlsCfg, err := tlsutil.ClientConfig(cfg.CAFile, cfg.CertFile, cfg.KeyFile, cfg.ServerName)
	if err != nil {
		return nil, fmt.Errorf("otlp tls: %w", err)
	}
	conn, err := grpc.NewClient(cfg.Endpoint,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)),
	)
	if err != nil {
		return nil, fmt.Errorf("otlp dial: %w", err)
	}
	return &Exporter{
		cfg:     cfg,
		log:     log,
		conn:    conn,
		client:  colmetricspb.NewMetricsServiceClient(conn),
		pending: make(map[string]*metricspb.ResourceMetrics),
	}, nil
}

// Stats returns the exporter counters.
func (e *Exporter) Stats() *Stats { return &e.stats }

// Add queues ResourceMetrics for the next batch. The ResourceMetrics pointer
// must not be mutated after this call.
func (e *Exporter) Add(rm *metricspb.ResourceMetrics) {
	if rm == nil || len(rm.Resource.GetAttributes()) == 0 {
		return
	}
	key := resourceKey(rm)
	e.mu.Lock()
	cur, ok := e.pending[key]
	if !ok {
		e.pending[key] = rm
	} else {
		if len(cur.ScopeMetrics) == 0 {
			cur.ScopeMetrics = rm.ScopeMetrics
		} else if len(rm.ScopeMetrics) > 0 {
			cur.ScopeMetrics[0].Metrics = append(cur.ScopeMetrics[0].Metrics, rm.ScopeMetrics[0].Metrics...)
		}
	}
	e.points += countPoints(rm)
	needsFlush := e.points >= e.cfg.BatchSize
	e.mu.Unlock()
	if needsFlush {
		e.Flush(context.Background())
	}
}

func resourceKey(rm *metricspb.ResourceMetrics) string {
	var b []byte
	for _, kv := range rm.Resource.GetAttributes() {
		b = append(b, kv.Key...)
		b = append(b, '=')
		b = append(b, kv.Value.GetStringValue()...)
		b = append(b, '\x00')
	}
	return string(b)
}

func countPoints(rm *metricspb.ResourceMetrics) int {
	n := 0
	for _, sm := range rm.ScopeMetrics {
		n += len(sm.Metrics)
	}
	return n
}

// Run flushes on the configured interval until ctx is cancelled, then flushes
// once more.
func (e *Exporter) Run(ctx context.Context) {
	t := time.NewTicker(e.cfg.Flush)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), e.cfg.Timeout)
			e.Flush(flushCtx)
			cancel()
			return
		case <-t.C:
			flushCtx, cancel := context.WithTimeout(context.Background(), e.cfg.Timeout)
			e.Flush(flushCtx)
			cancel()
		}
	}
}

// Flush sends the current batch to the collector.
func (e *Exporter) Flush(ctx context.Context) {
	e.mu.Lock()
	if e.points == 0 || len(e.pending) == 0 {
		e.mu.Unlock()
		return
	}
	batch := e.pending
	e.pending = make(map[string]*metricspb.ResourceMetrics)
	points := e.points
	e.points = 0
	e.mu.Unlock()

	req := &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: make([]*metricspb.ResourceMetrics, 0, len(batch)),
	}
	for _, rm := range batch {
		req.ResourceMetrics = append(req.ResourceMetrics, rm)
	}
	callCtx, cancel := context.WithTimeout(ctx, e.cfg.Timeout)
	defer cancel()
	if _, err := e.client.Export(callCtx, req); err != nil {
		e.stats.Errors.Add(1)
		e.stats.Dropped.Add(uint64(points))
		e.log.Warn("otlp export failed; batch dropped",
			"endpoint", e.cfg.Endpoint, "points", points, "err", err.Error())
		return
	}
	e.stats.Batches.Add(1)
	e.stats.Points.Add(uint64(points))
}

// Close closes the underlying gRPC connection.
func (e *Exporter) Close() error {
	return e.conn.Close()
}
