// Package adapter sets up an inference adapter for the given API type.
package adapter

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter/anthropic"
	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter/inference"
	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter/openai"
	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter/unstructured"
	"github.com/edgelesssys/continuum/inference-proxy/internal/encforward"
	"github.com/edgelesssys/continuum/inference-proxy/internal/secrets"
	"github.com/edgelesssys/continuum/internal/oss/compat"
	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
)

const (
	// InferenceAPIOpenAI is the name of the OpenAI adapter.
	InferenceAPIOpenAI = "openai"
	// InferenceAPIAnthropic is the name of the Anthropic adapter.
	InferenceAPIAnthropic = "anthropic"
	// InferenceAPIUnstructured is an adapter for the Unstructured API.
	InferenceAPIUnstructured = "unstructured"
)

// IsSupportedInferenceAPI returns whether the given API type is supported by the Continuum.
func IsSupportedInferenceAPI(apiType string) bool {
	switch strings.ToLower(apiType) {
	case InferenceAPIOpenAI, InferenceAPIUnstructured, InferenceAPIAnthropic:
		return true
	default:
		return false
	}
}

// New creates InferenceAdapters for the given API types. With enforceWatermarking, the OpenAI and
// Anthropic adapters keep generation requests watermarked ([inference.Adapter.WatermarkEnforcer]).
func New(
	apiTypes []string, workloadTasks []string, secrets *secrets.Secrets, ocspStatusFile string,
	plainForwarder plainForwarder, reporter inference.UsageReporter, enforceWatermarking bool, log *slog.Logger,
) ([]InferenceAdapter, error) {
	encForwarder := encforward.New(plainForwarder, secrets)
	// TODO(v1.66): drop the gate and the deprecation log once v1.65 is released.
	rejectDeprecatedWatermarkFields := compat.AtLeastMajorMinor(constants.Version(), 1, 66)
	var adapters []InferenceAdapter
	for _, apiType := range apiTypes {
		var adapter InferenceAdapter
		var err error
		switch strings.ToLower(apiType) {
		case InferenceAPIOpenAI:
			var a *openai.Adapter
			if a, err = openai.New(workloadTasks, secrets, ocspStatusFile, encForwarder, reporter, log); err == nil {
				a.EnforceWatermarking = enforceWatermarking
				a.RejectDeprecatedWatermarkFields = rejectDeprecatedWatermarkFields
				adapter = a
			}
		case InferenceAPIAnthropic:
			var a *anthropic.Adapter
			if a, err = anthropic.New(workloadTasks, secrets, ocspStatusFile, encForwarder, reporter, log); err == nil {
				a.EnforceWatermarking = enforceWatermarking
				a.RejectDeprecatedWatermarkFields = rejectDeprecatedWatermarkFields
				adapter = a
			}
		case InferenceAPIUnstructured:
			adapter, err = unstructured.New(encForwarder, log)
		default:
			return nil, fmt.Errorf("unknown API type %q", apiType)
		}
		if err != nil {
			return nil, fmt.Errorf("creating adapter for %q: %w", apiType, err)
		}
		adapters = append(adapters, adapter)
	}
	return adapters, nil
}

// InferenceAdapter forwards requests to the inference API and handles encryption/decryption of sensitive parts.
type InferenceAdapter interface {
	// RegisterRoutes registers the adapter's HTTP handlers on the given ServeMux.
	// Handlers should already have any necessary middleware (e.g., OCSP verification) applied.
	RegisterRoutes(mux *http.ServeMux)
	// HandlesCatchAll returns true if this adapter registers a catch-all "/" handler.
	// If any adapter handles catch-all, the server won't register its own 501 handler.
	HandlesCatchAll() bool
}

type plainForwarder interface {
	Forward(http.ResponseWriter, *http.Request, forwarder.RequestMutator, forwarder.ResponseMapper, ...forwarder.Opts)
}

// UnsupportedEndpoint returns 501 Not Implemented.
// To be used as the default handler for endpoints not supported by any adapter.
func UnsupportedEndpoint(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "unsupported endpoint", http.StatusNotImplemented)
}
