// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

// Package model provides utilities for handling models.
package model

import (
	"maps"
	"slices"
)

// Capabilities describes optional, model-specific controls advertised to clients.
type Capabilities struct {
	Effort                 Effort `json:"effort"`
	DefaultReasoningEffort string `json:"default_reasoning_effort"`
}

// Effort follows Anthropic's effort capability shape, extended with none.
type Effort struct {
	Supported bool              `json:"supported"`
	None      CapabilitySupport `json:"none"`
	Low       CapabilitySupport `json:"low"`
	Medium    CapabilitySupport `json:"medium"`
	High      CapabilitySupport `json:"high"`
	Max       CapabilitySupport `json:"max"`
}

// CapabilitySupport indicates whether a model supports a capability.
type CapabilitySupport struct {
	Supported bool `json:"supported"`
}

// Clone returns a deep copy, retaining nil for models without advertised capabilities.
func (c *Capabilities) Clone() *Capabilities {
	if c == nil {
		return nil
	}
	clone := *c
	return &clone
}

// Well-known model names.
const (
	OpenAIWhisperLargeV3 = "openai/whisper-large-v3"
	OpenAIGPTOSS120B     = "openai/gpt-oss-120b"
	VoxtralMini3b        = "voxtral-mini-3b"
	DeepSeekOCR2         = "deepseek-ocr-2"
	GLM53                = "glm-5.3"
	GLM52                = "glm-5.2"
	GLM53Flash           = "glm-5.3-flash"
	DeepSeekV41Flash     = "deepseek-v4.1-flash"
	Qwen3_0_6b           = "qwen3-0.6b"
	Qwen3Embedding4B     = "qwen3-embedding-4b"
)

const (
	// TokensPerAudioSecondWhisper is the conversion rate from audio tokens to audio seconds for [OpenAIWhisperLargeV3].
	TokensPerAudioSecondWhisper = 100
	// TokensPerAudioSecondVoxtral is the conversion rate from audio tokens to audio seconds for voxtral.
	TokensPerAudioSecondVoxtral = 25
	// TokenOverheadVoxtral is the fixed amount of tokens added by the voxtral model for each request.
	TokenOverheadVoxtral = 323
)

// modelMap maps model aliases to their billing names.
var modelMap = map[string]string{
	"gpt-oss-latest":        OpenAIGPTOSS120B,
	"glm-latest":            GLM53,
	GLM52:                   GLM53,
	"glm-flash-latest":      GLM53Flash,
	"deepseek-flash-latest": DeepSeekV41Flash,
	// The checkpoint DeepSeekV41Flash serves now. Pinned checkpoint names are removed when it changes.
	"deepseek-v4.1-flash-1214": DeepSeekV41Flash,
	"whisper-large-v3":         OpenAIWhisperLargeV3,
	"gpt-oss-120b":             OpenAIGPTOSS120B,
}

// Aliases returns the sorted alias names for filtering canonical model queries.
func Aliases() []string {
	return slices.Sorted(maps.Keys(modelMap))
}

// Resolve is used to ensure our code uses the full name of a model
// instead of pseudo names.
func Resolve(modelName string) string {
	// resolving model alias to DB IDs
	if fullName, ok := modelMap[modelName]; ok {
		return fullName
	}
	return modelName
}
