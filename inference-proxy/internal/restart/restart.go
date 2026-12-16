// Package restart drains the workload and restarts its container through the kubelet probes,
// while the pod stays.
package restart

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/edgelesssys/continuum/internal/mtls"
	"github.com/edgelesssys/continuum/internal/oss/logging"
	"github.com/edgelesssys/continuum/internal/oss/process"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

const (
	// readinessPropagation is the approximate time it takes for the kubelet to detect the workload as
	// not ready and for the apigateway to pick up this signal.
	readinessPropagation = 30 * time.Second
	// drainCap limits the wait for running requests. Requests still running afterwards are cut.
	drainCap = 3 * time.Minute
)

// vLLM's gauges of the requests it is running or has queued.
var requestGauges = []string{"vllm:num_requests_running", "vllm:num_requests_waiting"}

// allowedClientSAN is the identity of client of the CronJob allowed to restart the workload.
const allowedClientSAN = "replica-restart"

// ErrRestarting is returned by [Restarter.Restart] while an earlier restart has not ended yet.
var ErrRestarting = errors.New("workload is already restarting")

// ErrRestartedDuringDrain is returned by [Restarter.Restart] when the workload container restarted
// on its own during the drain.
var ErrRestartedDuringDrain = errors.New("workload container restarted during the drain")

// LivenessProber owns the workload's liveness. A restart asks it to fail liveness after the drain.
type LivenessProber interface {
	// Generation returns the workload's current start generation.
	Generation(ctx context.Context) (string, error)
	// RestartAfterDrain fails the liveness check until the generation advances past generation.
	RestartAfterDrain(ctx context.Context, generation string)
}

// Restarter drains the workload's requests and restarts the workload container.
type Restarter struct {
	prober      LivenessProber
	metricsURL  string
	httpClient  *http.Client
	propagation time.Duration
	drainCap    time.Duration
	log         *slog.Logger

	// mu guards the fields below.
	mu sync.Mutex
	// generation is the workload's start generation at the start of the restart, or empty if no
	// restart runs. A new generation means the workload container restarted, which ends the restart.
	generation string
}

// New returns a [Restarter]. prober reports the workload's start generation and fails its
// liveness after the drain. workloadMetricsURL serves vLLM's Prometheus metrics.
func New(prober LivenessProber, workloadMetricsURL string, log *slog.Logger) *Restarter {
	return &Restarter{
		prober:      prober,
		metricsURL:  workloadMetricsURL,
		httpClient:  &http.Client{Timeout: 5 * time.Second},
		propagation: readinessPropagation,
		drainCap:    drainCap,
		log:         log,
	}
}

// Serve serves POST /restart over mTLS, which starts a restart without waiting for it.
func (r *Restarter) Serve(ctx context.Context, listener net.Listener, mtlsIdentity mtls.Identity) error {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /restart", func(w http.ResponseWriter, req *http.Request) {
		if !r.Ready(req.Context()) {
			http.Error(w, ErrRestarting.Error(), http.StatusConflict)
			return
		}
		// The restart outlives the request.
		ctx := context.WithoutCancel(req.Context())
		go func() {
			r.log.InfoContext(ctx, "Restarting workload, draining its requests")
			if err := r.Restart(ctx); err != nil {
				switch {
				case errors.Is(err, ErrRestarting):
				case errors.Is(err, ErrRestartedDuringDrain):
					r.log.InfoContext(ctx, "Workload container restarted on its own during the drain")
				default:
					r.log.WarnContext(ctx, "Restarting workload failed", "error", err)
				}
			}
		}()
		w.WriteHeader(http.StatusAccepted)
	})
	server := &http.Server{
		Addr:      listener.Addr().String(),
		Handler:   mtls.RequireClientDNSSAN(allowedClientSAN, mux),
		ErrorLog:  logging.NewHTTPErrorLogger(r.log),
		TLSConfig: mtlsIdentity.ServerConfig(),
	}
	return process.HTTPServeContext(ctx, server, listener, r.log)
}

// Restart reports the workload as not ready and waits for readiness propagation to
// ensure no new requests are routed to it.
// After waiting until vLLM reports no request or the drain cap is reached,
// it has the prober fail the workload's liveness, so that the kubelet restarts it.
func (r *Restarter) Restart(ctx context.Context) (retErr error) {
	generation, err := r.prober.Generation(ctx)
	if err != nil {
		return fmt.Errorf("getting workload start generation: %w", err)
	}

	r.mu.Lock()
	r.endOnNewGenerationWithLock(ctx)
	if r.generation != "" {
		r.mu.Unlock()
		return ErrRestarting
	}
	r.generation = generation
	r.mu.Unlock()
	defer func() {
		if retErr != nil {
			r.mu.Lock()
			r.generation = ""
			r.mu.Unlock()
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(r.propagation):
	}

	timeout := time.After(r.drainCap)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
wait:
	for {
		// A new generation means the container restarted, so there is nothing left to drain.
		if gen, err := r.prober.Generation(ctx); err == nil && gen != generation {
			return ErrRestartedDuringDrain
		}
		// Unavailable metrics, wait until drain cap is reached.
		requests, err := r.requests(ctx)
		if err == nil && requests == 0 {
			r.log.InfoContext(ctx, "Workload drain completed")
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			if err != nil {
				r.log.InfoContext(ctx, "Workload drain timed out, request count unknown", "error", err)
			} else {
				r.log.InfoContext(ctx, "Workload drain timed out", "undrainedRequests", requests)
			}
			break wait
		case <-ticker.C:
		}
	}

	r.prober.RestartAfterDrain(ctx, generation)
	return nil
}

// requests returns the number of requests vLLM is running or has queued.
func (r *Restarter) requests(ctx context.Context) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.metricsURL, http.NoBody)
	if err != nil {
		return 0, err
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("getting workload metrics: %s", resp.Status)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("parsing workload metrics: %w", err)
	}

	var requests float64
	for _, name := range requestGauges {
		family, ok := families[name]
		if !ok {
			return 0, fmt.Errorf("workload metrics lack %s", name)
		}
		for _, m := range family.GetMetric() {
			requests += m.GetGauge().GetValue()
		}
	}
	return int(requests), nil
}

// Ready reports whether the workload may receive requests, which is false during a restart until
// the workload container has restarted.
func (r *Restarter) Ready(ctx context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.endOnNewGenerationWithLock(ctx)
	return r.generation == ""
}

// endOnNewGenerationWithLock ends the restart once the restarted container has advanced the start
// generation. A generation that cannot be read keeps the restart.
func (r *Restarter) endOnNewGenerationWithLock(ctx context.Context) {
	if r.generation == "" {
		return
	}
	generation, err := r.prober.Generation(ctx)
	if err != nil || generation == r.generation {
		return
	}
	r.generation = ""
}
