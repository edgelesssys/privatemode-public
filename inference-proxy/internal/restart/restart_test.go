package restart

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeVLLM serves vLLM's request gauges, or a 500 while running is negative.
func fakeVLLM(t *testing.T, running *atomic.Int64) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := running.Load()
		if n < 0 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, "# TYPE vllm:num_requests_running gauge\n"+
			"vllm:num_requests_running{engine=\"0\",model_name=\"m\"} %d\n"+
			"# TYPE vllm:num_requests_waiting gauge\n"+
			"vllm:num_requests_waiting{engine=\"0\",model_name=\"m\"} %d\n", n, n)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// fakeProber reports a start generation and records the generation that must restart.
type fakeProber struct {
	mu                sync.Mutex
	generation        string
	restartGeneration string
}

func (p *fakeProber) Generation(context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.generation, nil
}

func (p *fakeProber) RestartAfterDrain(_ context.Context, generation string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.restartGeneration = generation
}

func (p *fakeProber) set(generation string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation = generation
}

func (p *fakeProber) restarting() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.restartGeneration
}

func TestRestart(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	var running atomic.Int64
	running.Store(1)
	prober := &fakeProber{generation: "generation-1"}
	d := New(prober, fakeVLLM(t, &running), slog.Default())
	d.propagation = 10 * time.Millisecond

	drained := make(chan error)
	go func() {
		drained <- d.Restart(t.Context())
	}()
	require.Eventually(func() bool { return !d.Ready(t.Context()) }, time.Second, 10*time.Millisecond)

	// A second restart does not start while the first runs.
	require.ErrorIs(d.Restart(t.Context()), ErrRestarting)

	// The drain waits while vLLM reports requests.
	select {
	case err := <-drained:
		t.Fatalf("restart drained while vLLM reported requests: %v", err)
	case <-time.After(1500 * time.Millisecond):
	}
	assert.Empty(prober.restarting())

	running.Store(0)
	require.NoError(<-drained)
	assert.False(d.Ready(t.Context()))
	assert.Equal("generation-1", prober.restarting())

	// The restarted workload container advances the generation, which ends the restart.
	prober.set("generation-2")
	assert.True(d.Ready(t.Context()))
}
