// Package gateway wires gNMI subscriptions to the OTLP exporter.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmic/pkg/api"

	"github.com/darrenstarr/meridianciscomdt/internal/config"
	"github.com/darrenstarr/meridianciscomdt/internal/otlp"
	"github.com/darrenstarr/meridianciscomdt/internal/tlsutil"
	"github.com/darrenstarr/meridianciscomdt/internal/translate"
)

// Stats tracks gNMI-side counters.
type Stats struct {
	Notifications atomic.Uint64
	Points        atomic.Uint64
	Strings       atomic.Uint64
	Counters      atomic.Uint64
	Skipped       atomic.Uint64
	SyncResponses atomic.Uint64
	Errors        atomic.Uint64
}

// Gateway owns targets, subscriptions and the exporter.
type Gateway struct {
	cfg   *config.Config
	log   *slog.Logger
	exp   *otlp.Exporter
	stats Stats
	wg    sync.WaitGroup
}

// New creates a gateway from a validated config.
func New(cfg *config.Config, log *slog.Logger) (*Gateway, error) {
	exp, err := otlp.New(context.Background(), otlp.Config{
		Endpoint:   cfg.OTLP.Endpoint,
		ServerName: cfg.OTLP.ServerName,
		CAFile:     cfg.OTLP.CAFile,
		CertFile:   cfg.OTLP.CertFile,
		KeyFile:    cfg.OTLP.KeyFile,
		Timeout:    cfg.OTLP.Timeout.D(),
		BatchSize:  cfg.OTLP.BatchSize,
		Flush:      cfg.FlushInterval.D(),
	}, log)
	if err != nil {
		return nil, err
	}
	return &Gateway{cfg: cfg, log: log, exp: exp}, nil
}

// Stats returns a snapshot of the gNMI counters.
func (g *Gateway) Stats() map[string]uint64 {
	es := g.exp.Stats()
	return map[string]uint64{
		"gnmi_notifications": g.stats.Notifications.Load(),
		"gnmi_points":        g.stats.Points.Load(),
		"gnmi_strings":       g.stats.Strings.Load(),
		"gnmi_counters":      g.stats.Counters.Load(),
		"gnmi_skipped":       g.stats.Skipped.Load(),
		"gnmi_syncs":         g.stats.SyncResponses.Load(),
		"gnmi_errors":        g.stats.Errors.Load(),
		"otlp_batches":       es.Batches.Load(),
		"otlp_points":        es.Points.Load(),
		"otlp_errors":        es.Errors.Load(),
		"otlp_dropped":       es.Dropped.Load(),
	}
}

// Run starts all target subscriptions and blocks until ctx is cancelled.
func (g *Gateway) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer g.exp.Close()

	go g.exp.Run(runCtx)
	go g.logStats(runCtx)

	var startErr error
	var errMu sync.Mutex
	for _, tc := range g.cfg.Targets {
		tc := tc
		g.wg.Add(1)
		go func() {
			defer g.wg.Done()
			if err := g.runTarget(runCtx, tc); err != nil && runCtx.Err() == nil {
				g.log.Error("target stopped", "target", tc.Name, "err", err.Error())
				errMu.Lock()
				if startErr == nil {
					startErr = fmt.Errorf("target %s: %w", tc.Name, err)
				}
				errMu.Unlock()
			}
		}()
	}
	g.wg.Wait()
	errMu.Lock()
	defer errMu.Unlock()
	if startErr != nil {
		return startErr
	}
	return nil
}

func (g *Gateway) logStats(ctx context.Context) {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.log.Info("stats", "counters", g.Stats())
		}
	}
}

func (g *Gateway) runTarget(ctx context.Context, tc config.TargetConfig) error {
	tlsCfg, err := tlsutil.ClientConfig(tc.CAFile, tc.CertFile, tc.KeyFile, tc.ServerName)
	if err != nil {
		return fmt.Errorf("tls config: %w", err)
	}
	opts := []api.TargetOption{
		api.Name(tc.Name),
		api.Address(tc.Address),
		api.Timeout(tc.Timeout.D()),
		api.TLSConfig(tlsCfg),
	}
	if tc.UsernameFile != "" {
		user, err := readSecret(tc.UsernameFile)
		if err != nil {
			return fmt.Errorf("username secret: %w", err)
		}
		pass, err := readSecret(tc.PasswordFile)
		if err != nil {
			return fmt.Errorf("password secret: %w", err)
		}
		if user != "" {
			opts = append(opts, api.Username(user), api.Password(pass))
		}
	}
	tg, err := api.NewTarget(opts...)
	if err != nil {
		return err
	}
	tg.Config.RetryTimer = tc.RetryInterval.D()
	if err := tg.CreateGNMIClient(ctx); err != nil {
		return fmt.Errorf("create gnmi client: %w", err)
	}
	defer tg.Close()
	g.log.Info("gNMI client created",
		"target", tc.Name, "address", tc.Address, "server_name", tc.ServerName)

	go g.logCapabilities(ctx, tg.Client, tc.Name)

	targetInfo := translate.Target{
		Name:       tc.Name,
		Address:    tc.Address,
		Attributes: tc.ResourceAttributes,
	}
	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()
	var subWG sync.WaitGroup
	for _, subName := range g.cfg.SubscriptionsFor(tc) {
		subCfg, ok := g.cfg.FindSubscription(subName)
		if !ok {
			return fmt.Errorf("unknown subscription %q", subName)
		}
		req, err := buildSubscribeRequest(subCfg, tc.Encoding)
		if err != nil {
			return fmt.Errorf("subscription %s: %w", subName, err)
		}
		respCh, errCh := tg.SubscribeStreamChan(subCtx, req, subName)
		subWG.Add(1)
		go func() {
			defer subWG.Done()
			g.consume(subCtx, tc, targetInfo, subName, respCh, errCh)
		}()
		g.log.Info("subscription started", "target", tc.Name, "subscription", subName,
			"paths", len(subCfg.Paths), "mode", subCfg.ModeDefault)
	}
	subWG.Wait()
	return nil
}

func (g *Gateway) logCapabilities(ctx context.Context, client gnmi.GNMIClient, target string) {
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := client.Capabilities(callCtx, &gnmi.CapabilityRequest{})
	if err != nil {
		g.log.Warn("gNMI capabilities failed", "target", target, "err", err.Error())
		return
	}
	models := make([]string, 0, len(resp.GetSupportedModels()))
	for _, m := range resp.GetSupportedModels() {
		models = append(models, m.GetName())
	}
	g.log.Info("gNMI capabilities",
		"target", target,
		"gnmi_version", resp.GetGNMIVersion(),
		"encodings", resp.GetSupportedEncodings(),
		"supported_models", len(models))
}

func readSecret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func buildSubscribeRequest(sub *config.SubscriptionConfig, encoding string) (*gnmi.SubscribeRequest, error) {
	opts := []api.GNMIOption{
		api.SubscriptionListMode("stream"),
		api.Encoding(encoding),
	}
	for _, p := range sub.Paths {
		popts := []api.GNMIOption{
			api.Path(p.Path),
			api.SubscriptionMode(p.Mode),
		}
		if p.SampleInterval.D() > 0 && p.Mode == "sample" {
			popts = append(popts, api.SampleInterval(p.SampleInterval.D()))
		}
		if p.HeartbeatInterval.D() > 0 {
			popts = append(popts, api.HeartbeatInterval(p.HeartbeatInterval.D()))
		}
		if p.SuppressRedundant {
			popts = append(popts, api.SuppressRedundant(true))
		}
		opts = append(opts, api.Subscription(popts...))
	}
	return api.NewSubscribeRequest(opts...)
}

func (g *Gateway) consume(ctx context.Context, tc config.TargetConfig, target translate.Target, subName string,
	respCh <-chan *gnmi.SubscribeResponse, errCh <-chan error) {
	for {
		select {
		case <-ctx.Done():
			return
		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				g.log.Info("subscription closed", "target", tc.Name, "subscription", subName)
				return
			}
			g.stats.Errors.Add(1)
			g.log.Warn("subscription error", "target", tc.Name, "subscription", subName,
				"err", err.Error())
		case rsp, ok := <-respCh:
			if !ok {
				g.log.Info("subscription response channel closed", "target", tc.Name, "subscription", subName)
				return
			}
			if rsp == nil {
				continue
			}
			switch r := rsp.Response.(type) {
			case *gnmi.SubscribeResponse_Update:
				rm, st := translate.Notification(target, r.Update, time.Now())
				g.stats.Notifications.Add(1)
				g.stats.Points.Add(uint64(st.Points))
				g.stats.Strings.Add(uint64(st.Strings))
				g.stats.Counters.Add(uint64(st.Counters))
				g.stats.Skipped.Add(uint64(st.Skipped))
				if rm != nil {
					g.exp.Add(rm)
				}
			case *gnmi.SubscribeResponse_SyncResponse:
				g.stats.SyncResponses.Add(1)
				g.log.Info("subscription in sync", "target", tc.Name, "subscription", subName)
			}
		}
	}
}
