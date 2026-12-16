// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package mutators

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestStrictJSONValidator(t *testing.T) {
	testCases := map[string]struct {
		body    string
		wantErr bool
	}{
		"valid":                {body: `{"model":"m","messages":[{"role":"user","content":"hi"}]}`},
		"empty body":           {body: ``},
		"duplicate key":        {body: `{"stream":false,"stream":true}`, wantErr: true},
		"nested duplicate key": {body: `{"stream_options":{"include_usage":true,"include_usage":false}}`, wantErr: true},
		"invalid UTF-8":        {body: "{\"content\":\"\xff\"}", wantErr: true},
		"lone surrogate":       {body: `{"content":"\ud800"}`, wantErr: true},
		"syntax error":         {body: `{"stream":true`, wantErr: true},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(tc.body))

			err := StrictJSONValidator(req)

			if !tc.wantErr {
				assert.NoError(err)
				body, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				assert.Equal(tc.body, string(body))
				return
			}
			assert.ErrorIs(err, ErrInvalidJSON)
			var fwdErr *forwarder.Error
			require.ErrorAs(t, err, &fwdErr)
			assert.Equal(http.StatusBadRequest, fwdErr.StatusCode)
		})
	}
}

func TestContentLengthTokensInjector(t *testing.T) {
	for name, tc := range map[string]struct {
		endpoint  string
		modelName string
		body      string
		want      string
	}{
		"empty":                               {endpoint: "/v1/chat/completions", body: `{}`, want: "0"},
		"completion":                          {endpoint: "/v1/completions", body: `{"prompt":"abcdefgh","suffix":"ijkl"}`, want: "3"},
		"round down":                          {endpoint: "/v1/completions", body: `{"prompt":"abcdefg"}`, want: "1"},
		"system prompt":                       {endpoint: "/v1/messages", body: `{"system":"abcdefgh"}`, want: "2"},
		"tools":                               {endpoint: "/v1/chat/completions", body: `{"tools":[{}]}`, want: "1"},
		"messages":                            {endpoint: "/v1/chat/completions", body: `{"messages":[{"role":"user","content":"hello"}]}`, want: "8"},
		"ignore metadata":                     {endpoint: "/v1/completions", body: `{"prompt":"abcdefgh","model":"some-model","cache_salt":"salt","max_tokens":100}`, want: "2"},
		"embedding":                           {endpoint: "/v1/embeddings", body: `{"input":"abcdefgh"}`, want: "2"},
		"embedding batch":                     {endpoint: "/v1/embeddings", body: `{"input":["abcd","efgh"]}`, want: "3"},
		"completion ignores input":            {endpoint: "/v1/completions", body: `{"prompt":"abcdefgh","input":"ijklmnop"}`, want: "2"},
		"chat ignores input":                  {endpoint: "/v1/chat/completions", body: `{"messages":[{"role":"user","content":"hello"}],"input":"ijklmnop"}`, want: "8"},
		"messages ignores input":              {endpoint: "/v1/messages", body: `{"system":"abcdefgh","input":"ijklmnop"}`, want: "2"},
		"embedding ignores completion fields": {endpoint: "/v1/embeddings", body: `{"input":"abcdefgh","prompt":"ijklmnop","suffix":"qrst","system":"uvwx","tools":[{}],"messages":[{}]}`, want: "2"},
		"empty audio":                         {endpoint: "/v1/audio/transcriptions", want: "323"},
		"short audio":                         {endpoint: "/v1/audio/transcriptions", body: "x", want: "348"},
		"one second":                          {endpoint: "/v1/audio/transcriptions", body: strings.Repeat("x", 8*1024), want: "348"},
		"partial second":                      {endpoint: "/v1/audio/transcriptions", body: strings.Repeat("x", 8*1024+1), want: "373"},
		"empty whisper audio":                 {endpoint: "/v1/audio/transcriptions", modelName: "openai/whisper-large-v3", want: "0"},
		"whisper audio":                       {endpoint: "/v1/audio/transcriptions", modelName: "openai/whisper-large-v3", body: "x", want: "100"},
		"whisper alias":                       {endpoint: "/v1/audio/transcriptions", modelName: "whisper-large-v3", body: strings.Repeat("x", 8*1024), want: "100"},
		"whisper partial second":              {endpoint: "/v1/audio/transcriptions", modelName: "whisper-large-v3", body: strings.Repeat("x", 8*1024+1), want: "200"},
		"voxtral audio":                       {endpoint: "/v1/audio/transcriptions", modelName: "voxtral-mini-3b", body: "x", want: "348"},
		"unknown audio model":                 {endpoint: "/v1/audio/transcriptions", modelName: "unknown", body: "x", want: "348"},
		"unstructured":                        {endpoint: "/unstructured/general/v0/general", body: "document content", want: "0"},
		"unstructured upstream":               {endpoint: "/general/v0/general", body: "document content", want: "0"},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.endpoint, strings.NewReader(tc.body))
			r.ContentLength = -1
			r.Header.Set(constants.PrivatemodeTargetModel, tc.modelName)
			r.Header.Set(constants.PrivatemodeContentLengthTokensHeader, "9999")
			require.NoError(t, ContentLengthTokensInjector(r))
			assert.Equal(t, tc.want, r.Header.Get(constants.PrivatemodeContentLengthTokensHeader))
			assert.Empty(t, r.Header.Get(constants.PrivatemodeShardKeyHeader))
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.body, string(body))
		})
	}
}

func TestEstimateAudioDuration(t *testing.T) {
	for name, tc := range map[string]struct {
		audioTokens int64
		modelName   string
		wantSeconds int64
	}{
		"empty whisper":          {modelName: "openai/whisper-large-v3"},
		"whisper":                {audioTokens: 200, modelName: "openai/whisper-large-v3", wantSeconds: 2},
		"whisper alias":          {audioTokens: 200, modelName: "whisper-large-v3", wantSeconds: 2},
		"whisper whole seconds":  {audioTokens: 199, modelName: "whisper-large-v3", wantSeconds: 1},
		"empty voxtral":          {modelName: "voxtral-mini-3b"},
		"below voxtral overhead": {audioTokens: 100, modelName: "voxtral-mini-3b"},
		"voxtral overhead":       {audioTokens: 323, modelName: "voxtral-mini-3b"},
		"voxtral":                {audioTokens: 373, modelName: "voxtral-mini-3b", wantSeconds: 2},
		"voxtral whole seconds":  {audioTokens: 372, modelName: "voxtral-mini-3b", wantSeconds: 1},
		"unknown model":          {audioTokens: 348, modelName: "unknown", wantSeconds: 1},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.wantSeconds, EstimateAudioDuration(tc.audioTokens, tc.modelName))
		})
	}
}

func TestGenerateShardKey(t *testing.T) {
	cacheSalt := "test-salt"

	// Test different token count ranges to verify k calculation
	testCases := map[string]struct {
		contentLength     int
		contentHashLength int
		contentKey        string
		expectError       bool
	}{
		"empty":                 {contentLength: 0, contentHashLength: 0},
		"1->0, block size 16*4": {contentLength: 1, contentHashLength: 0},
		// 1 block of 16 tokens
		"63->1, block size 16*4": {contentLength: 16*4 - 1, contentHashLength: 0},
		"64->1, block size 16*4": {contentLength: 16 * 4, contentHashLength: 1, contentKey: "Q"},
		// 2 blocks of 16 tokens
		"127->1, block size 16*4": {contentLength: 32*4 - 1, contentHashLength: 1, contentKey: "Q"},
		"128->2, block size 16*4": {contentLength: 32 * 4, contentHashLength: 2, contentKey: "QK"},
		"129->2, block size 16*4": {contentLength: 32*4 + 1, contentHashLength: 2, contentKey: "QK"},
		// 3 blocks of 16 tokens
		"191->2, block size 16*4":        {contentLength: 48*4 - 1, contentHashLength: 2, contentKey: "QK"},
		"192->3, block size 16*4":        {contentLength: 48 * 4, contentHashLength: 3, contentKey: "QKx"},
		"193->3, block size 16*4":        {contentLength: 48*4 + 1, contentHashLength: 3, contentKey: "QKx"},
		"4095->63, block size 16*4":      {contentLength: 1024*4 - 1, contentHashLength: 63, contentKey: "QKxToFQ1MRRq7Cv3lYFdwK6SCGf2xm2Lb85NGe7Z+Zy8goI7wAWd/zYccoVSVlj"},
		"4096->64, block size 128*4":     {contentLength: 1024 * 4, contentHashLength: 64, contentKey: "QKxToFQ1MRRq7Cv3lYFdwK6SCGf2xm2Lb85NGe7Z+Zy8goI7wAWd/zYccoVSVljT"},
		"4097->64, block size 128*4":     {contentLength: 1024*4 + 1, contentHashLength: 64, contentKey: "QKxToFQ1MRRq7Cv3lYFdwK6SCGf2xm2Lb85NGe7Z+Zy8goI7wAWd/zYccoVSVljT"},
		"4607->64, block size 128*4":     {contentLength: (1024+128)*4 - 1, contentHashLength: 64, contentKey: "QKxToFQ1MRRq7Cv3lYFdwK6SCGf2xm2Lb85NGe7Z+Zy8goI7wAWd/zYccoVSVljT"},
		"4608->65, block size 128*4":     {contentLength: (1024 + 128) * 4, contentHashLength: 65, contentKey: "QKxToFQ1MRRq7Cv3lYFdwK6SCGf2xm2Lb85NGe7Z+Zy8goI7wAWd/zYccoVSVljTI"},
		"100k-1, block size 128*4":       {contentLength: 100_096*4 - 1, contentHashLength: 64 + 773},
		"100k, block size 1024*4":        {contentLength: 100_096 * 4, contentHashLength: 64 + 774},
		"100k+1, block size 1024*4":      {contentLength: 100_096*4 + 1, contentHashLength: 64 + 774},
		"100k+1024-1, block size 1024*4": {contentLength: (100_096+1024)*4 - 1, contentHashLength: 64 + 774},
		"100k+1024, block size 1024*4":   {contentLength: (100_096 + 1024) * 4, contentHashLength: 64 + 774 + 1},
		"1M, block size 1024*4":          {contentLength: 1_000_000 * 4, contentHashLength: 64 + 774 + 878},
		"2M, block size 1024*4":          {contentLength: 2_000_000 * 4, contentHashLength: 64 + 774 + 1855},
		"2M+0.75, block size 1024*4":     {contentLength: 2_000_000*4 + 3, contentHashLength: 64 + 774 + 1855},
		"2M+1, error":                    {contentLength: 2_000_000*4 + 4, contentHashLength: -1, expectError: true},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			content := string(bytes.Repeat([]byte("a"), tc.contentLength))

			shardKey, err := generateShardKey(cacheSalt, content)

			if tc.expectError {
				require.Error(err)
				return
			}

			require.NoError(err)

			// "saltHash-contentHash"
			shardKeyLength := constants.CacheSaltHashLength + tc.contentHashLength
			if tc.contentHashLength > 0 {
				shardKeyLength++ // '-'
			}
			assert.Len(shardKey, shardKeyLength)

			if len(tc.contentKey) > 0 {
				actualContentHash := shardKey[constants.CacheSaltHashLength:]
				assert.Equal("-"+tc.contentKey, actualContentHash)
			}
		})
	}
}

// TestGenerateShardKeyHeaderBudget checks that the longest key fits the 4k header line budget
// we assume for client-side proxies.
func TestGenerateShardKeyHeaderBudget(t *testing.T) {
	content := string(bytes.Repeat([]byte("a"), maxShardKeyTokens*constants.ShardKeyCharsPerToken))
	shardKey, err := generateShardKey("test-salt", content)
	require.NoError(t, err)
	assert.Less(t, len(constants.PrivatemodeShardKeyHeader+": "+shardKey), 4096)
}

// imageDataURL builds a base64 data URL with rawBytes of random image data.
func imageDataURL(t *testing.T, rawBytes int) string {
	t.Helper()
	raw := make([]byte, rawBytes)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw)
}

// part is one content part. Its fields cover every layout the injector must handle across the
// OpenAI and Anthropic formats; building the body with json.Marshal (see makeBody) guarantees
// valid escaping for any input. omitempty keeps each part minimal, and the pointer Text
// distinguishes an absent text field from a present-but-empty one (the empty-value test).
type part struct {
	Type     string         `json:"type"`
	Text     *string        `json:"text,omitempty"`      // text part
	ImageURL any            `json:"image_url,omitempty"` // OpenAI: {"url":...} object or a bare string
	Source   map[string]any `json:"source,omitempty"`    // Anthropic: {"type":...,"data"|"url":...}
	Content  []part         `json:"content,omitempty"`   // Anthropic tool_result nesting
}

func ptr[T any](v T) *T { return &v }

// makeBody marshals a chat-completions body with one user message per parts slice and an
// optional cache salt. json.Marshal handles all escaping, so callers pass raw values.
func makeBody(t *testing.T, cacheSalt string, messages ...[]part) string {
	t.Helper()
	type message struct {
		Role    string `json:"role"`
		Content []part `json:"content"`
	}
	msgs := make([]message, 0, len(messages))
	for _, parts := range messages {
		msgs = append(msgs, message{Role: "user", Content: parts})
	}
	b, err := json.Marshal(struct {
		CacheSalt string    `json:"cache_salt,omitempty"`
		Messages  []message `json:"messages"`
	}{CacheSalt: cacheSalt, Messages: msgs})
	require.NoError(t, err)
	return string(b)
}

// chatBodyWithImage builds a /chat/completions body with a text part and an image part.
func chatBodyWithImage(t *testing.T, cacheSalt, text, imageURL string) string {
	return makeBody(t, cacheSalt, []part{
		{Type: "text", Text: ptr(text)},
		{Type: "image_url", ImageURL: map[string]any{"url": imageURL}},
	})
}

// runInjector runs the ShardKeyInjector mutator (with an empty default cache salt) on a
// request with the given body.
func runInjector(t *testing.T, body string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, constants.OpenAIChatCompletionsEndpoint, strings.NewReader(body))
	require.NoError(t, ShardKeyInjector("")(r))
	return r
}

// wantTokens returns the token count for a body whose only shard content is its messages
// array, with each image swapped for a one-embedding placeholder. The placeholder keeps the
// surrounding quotes, so messages length changes by placeholderLen + 2 - len(rawToken) per
// image, where rawToken is the JSON-encoded value (matching what writeWithPlaceholders substitutes,
// including any escaping). Result is divided into tokens.
func wantTokens(t *testing.T, body string, images ...string) int {
	t.Helper()
	const placeholderLen = constants.ImageEmbeddingTokens * constants.ShardKeyCharsPerToken
	contentLen := len(gjson.Get(body, "messages").String())
	for _, img := range images {
		raw, err := json.Marshal(img)
		require.NoError(t, err)
		contentLen += placeholderLen + 2 - len(raw)
	}
	return contentLen / constants.ShardKeyCharsPerToken
}

func TestShardKeyInjectorImages(t *testing.T) {
	// 4 MiB of raw data -> >5 MiB of base64. Counted as raw bytes this would be ~1.4M tokens
	// and exceed the 1M shard key limit; counted by embedding size it is one embedding.
	largeImg := imageDataURL(t, 4*1024*1024)
	require.Greater(t, len(largeImg), 4*1024*1024)

	// Three random test images.
	img1, img2, img3 := imageDataURL(t, 2048), imageDataURL(t, 2048), imageDataURL(t, 2048)

	// Adversarial URL with chars that JSON escapes (quote, backslash, newline): matching on the
	// decoded value would miss it; matching on the raw token bounds it. json.Marshal makes the
	// escaping exact.
	escapedImageURL := "data:image/png;base64," + strings.Repeat("A", 5*1024*1024) + "\"\\\nABC"

	testCases := map[string]struct {
		body         string
		images       []string // images embedded in body, used to derive the expected token count
		wantShardKey bool
	}{
		"large image not rejected": {
			body:   chatBodyWithImage(t, "salt", "describe this", largeImg),
			images: []string{largeImg}, wantShardKey: true,
		},
		"multiple images per message and across messages each count as an embedding": {
			body: makeBody(
				t, "salt",
				[]part{
					{Type: "image_url", ImageURL: map[string]any{"url": img1}},
					{Type: "image_url", ImageURL: map[string]any{"url": img2}},
				},
				[]part{{Type: "image_url", ImageURL: map[string]any{"url": img3}}},
			),
			images: []string{img1, img2, img3}, wantShardKey: true,
		},
		"the same image twice counts as two embeddings": {
			body: makeBody(t, "salt", []part{
				{Type: "image_url", ImageURL: map[string]any{"url": img1}},
				{Type: "image_url", ImageURL: map[string]any{"url": img1}},
			}),
			images: []string{img1, img1}, wantShardKey: true,
		},
		"content length is set without a shard key": {
			// No cache_salt and an empty default salt -> no shard key, but the token count is set.
			body:   chatBodyWithImage(t, "", "hi", img1),
			images: []string{img1},
		},
		"openai string-form image_url counted by embedding size": {
			body: makeBody(t, "salt", []part{
				{Type: "image_url", ImageURL: img1},
			}),
			images: []string{img1}, wantShardKey: true,
		},
		"anthropic base64 image counted by embedding size": {
			body: makeBody(t, "salt", []part{
				{Type: "image", Source: map[string]any{"type": "base64", "data": img1}},
			}),
			images: []string{img1}, wantShardKey: true,
		},
		"anthropic url image counted by embedding size": {
			body: makeBody(t, "salt", []part{
				{Type: "image", Source: map[string]any{"type": "url", "url": img1}},
			}),
			images: []string{img1}, wantShardKey: true,
		},
		"anthropic tool-result nested image counted by embedding size": {
			// Tool results nest the image one level deeper (content[].content[].source.data).
			body: makeBody(t, "salt", []part{
				{Type: "tool_result", Content: []part{
					{Type: "image", Source: map[string]any{"type": "base64", "data": img1}},
				}},
			}),
			images: []string{img1}, wantShardKey: true,
		},
		"empty image value is skipped, not over-matched": {
			// res.Raw is `""`; replacing it would rewrite every empty string (here the text part).
			body: makeBody(t, "salt", []part{
				{Type: "text", Text: ptr("")},
				{Type: "image_url", ImageURL: map[string]any{"url": ""}},
			}),
			wantShardKey: true,
		},
		"image with JSON-escaped characters is still bounded": {
			body: makeBody(t, "salt", []part{
				{Type: "image_url", ImageURL: map[string]any{"url": escapedImageURL}},
			}),
			images: []string{escapedImageURL}, wantShardKey: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			r := runInjector(t, tc.body)

			shardKey := r.Header.Get(constants.PrivatemodeShardKeyHeader)
			if tc.wantShardKey {
				// A non-empty shard key also confirms generation did not overflow the 1M limit.
				assert.NotEmpty(shardKey)
			} else {
				assert.Empty(shardKey)
			}

			tokens, err := strconv.Atoi(r.Header.Get(constants.PrivatemodeContentLengthTokensHeader))
			require.NoError(err)
			assert.Equal(wantTokens(t, tc.body, tc.images...), tokens)
		})
	}
}

func TestShardKeyInjectorImageContent(t *testing.T) {
	assert := assert.New(t)

	bodyA := chatBodyWithImage(t, "salt", "hello", imageDataURL(t, 1024))
	bodyB := chatBodyWithImage(t, "salt", "hello", imageDataURL(t, 1024))

	keyA := runInjector(t, bodyA).Header.Get(constants.PrivatemodeShardKeyHeader)
	keyB := runInjector(t, bodyB).Header.Get(constants.PrivatemodeShardKeyHeader)
	keyARepeat := runInjector(t, bodyA).Header.Get(constants.PrivatemodeShardKeyHeader)

	assert.NotEmpty(keyA)
	assert.Equal(keyA, keyARepeat, "same content must yield the same shard key")
	assert.NotEqual(keyA, keyB, "different images must yield different shard keys")
}

func TestShardKeyInjectorGolden(t *testing.T) {
	text := func(s string) string { return strings.Repeat(s, 100) }
	for name, tc := range map[string]struct {
		body    string
		wantKey string
	}{
		"chat completions": {
			body: `{"cache_salt":"salt","messages":[{"role":"user","content":[` +
				`{"type":"image_url","image_url":{"url":"data:image/png;base64,aW1n"}},` +
				`{"type":"text","text":"` + text("m") + `"}]}],"tools":[{"name":"` + text("t") + `"}]}`,
			wantKey: "63479ad69a090b25-qtYQq5cZdZM+AZDuaQebfu5T4O68RHTwgUMKOCqcPrScCnwY/Jh2C1Q2CrvXkvxqJ2Dy9LcamEib4yPKRa4klz8Y",
		},
		"messages": {
			body: `{"cache_salt":"salt","messages":[{"role":"user","content":[` +
				`{"type":"image","source":{"type":"base64","data":"aW1n"}},` +
				`{"type":"text","text":"` + text("m") + `"}]}],"tools":[{"name":"` + text("t") + `"}],` +
				`"system":"` + text("s") + `"}`,
			wantKey: "63479ad69a090b25-OyW9qFozY7k/8zVk3YRYT01EuHuJH6T3f3PihdGZxAj9kfuAtXfkspBHloCEDQG1tkHkxeV5ySS0I5byhf3jDNrP",
		},
		"completions": {
			body:    `{"cache_salt":"salt","suffix":"` + text("s") + `","prompt":"` + text("p") + `"}`,
			wantKey: "63479ad69a090b25-kbO",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.wantKey, runInjector(t, tc.body).Header.Get(constants.PrivatemodeShardKeyHeader))
		})
	}
}

func TestImagePlaceholder(t *testing.T) {
	assert := assert.New(t)

	p := imagePlaceholder("some-image-data")
	// The placeholder makes the image count as exactly one embedding worth of tokens.
	assert.Len(p, constants.ImageEmbeddingTokens*constants.ShardKeyCharsPerToken)
	assert.Equal(constants.ImageEmbeddingTokens, len(p)/constants.ShardKeyCharsPerToken)
	// It is the sha256 hex hash repeated, so it starts with that hash.
	assert.True(strings.HasPrefix(p, fmt.Sprintf("%x", sha256.Sum256([]byte("some-image-data")))))
	// Different data yields a different placeholder.
	assert.NotEqual(p, imagePlaceholder("other-image-data"))
}

func BenchmarkGenerateShardKey_1M(b *testing.B) {
	cacheSalt := "test-salt"
	// 1M tokens -> contentLength: 1_000_000 * 4 (see unit test)
	content := string(bytes.Repeat([]byte("a"), 1_000_000*4))

	start := time.Now()
	for b.Loop() {
		if _, err := generateShardKey(cacheSalt, content); err != nil {
			b.Fatalf("unexpected error: %v", err)
		}
	}
	avg := time.Since(start) / time.Duration(b.N)

	// 1 Mio tokens take about 2.5ms on a Mac M2 and ~20ms in CI; enforce <50ms per op.
	assert.Less(b, avg, 50*time.Millisecond, "shard key generation too slow")
}

func TestShardContentLen(t *testing.T) {
	img1, img2 := imageDataURL(t, 64), imageDataURL(t, 64)
	for name, tc := range map[string]struct {
		body    string
		wantLen int
	}{
		"no messages": {
			wantLen: 12,
			body:    `{"prompt":"abc","suffix":"de","system":"sys","tools":[{}]}`,
		},
		"string content": {
			wantLen: 35,
			body:    `{"messages":[{"role":"user","content":"hello"}]}`,
		},
		"all formats": {
			wantLen: 98586,
			body: `{"system":"s","messages":[{"content":[` +
				`{"type":"image_url","image_url":{"url":"` + img1 + `"}},` +
				`{"type":"image_url","image_url":"` + img2 + `"},` +
				`{"type":"image","source":{"type":"base64","data":"` + img1 + `x"}},` +
				`{"type":"image","source":{"type":"url","url":"` + img2 + `x"}},` +
				`{"type":"tool_result","content":[` +
				`{"type":"image","source":{"data":"` + img1 + `y","url":"` + img2 + `y"}}]}` +
				`]}]}`,
		},
		"url before data": {
			wantLen: 32815,
			body:    `{"messages":[{"content":[{"source":{"url":"` + img1 + `","data":"` + img2 + `"}}]}]}`,
		},
		"tool result before source": {
			wantLen: 32841,
			body: `{"messages":[{"content":[{"content":[{"source":{"data":"` + img1 + `"}}],` +
				`"source":{"data":"` + img2 + `"}}]}]}`,
		},
		"repeated image": {
			wantLen: 49240,
			body: `{"messages":[{"content":[{"image_url":"` + img1 + `"},{"image_url":"` + img1 + `"}]},` +
				`{"content":[{"image_url":{"url":"` + img1 + `"}}]}]}`,
		},
		"empty and non-string images": {
			wantLen: 241,
			body: `{"messages":[{"content":[{"type":"text","text":""},{"image_url":""},` +
				`{"image_url":{"url":5}},{"source":{"data":null}},{"source":{"url":["` + img1 +
				`"]}}]}]}`,
		},
		"escaped image": {
			wantLen: 16416,
			body:    `{"messages":[{"content":[{"image_url":"a\"b\\c\ndé"}]}]}`,
		},
		"messages as JSON string": {
			wantLen: 16416,
			body:    `{"messages":"[{\"content\":[{\"image_url\":\"` + img1 + `\"}]}]"}`,
		},
		"messages object": {
			wantLen: 146,
			body:    `{"messages":{"a":{"content":[{"image_url":"` + img1 + `"}]}}}`,
		},
		"content object": {
			wantLen: 146,
			body:    `{"messages":[{"content":{"a":{"image_url":"` + img1 + `"}}}]}`,
		},
		"nested content object": {
			wantLen: 166,
			body:    `{"messages":[{"content":[{"content":{"a":{"source":{"data":"` + img1 + `"}}}}]}]}`,
		},
		"non-object parts": {
			wantLen: 170,
			body: `{"messages":[1,"x",[{"content":[{"image_url":"` + img1 +
				`"}]}],{"content":[2,[3]]}]}`,
		},
		"other media": {
			wantLen: 647,
			body: `{"messages":[{"content":[{"type":"video_url","video_url":{"url":"` + img1 + `"}},` +
				`{"type":"audio_url","audio_url":{"url":"` + img1 + `"}},` +
				`{"type":"input_audio","input_audio":{"data":"` + img2 + `","format":"wav"}},` +
				`{"type":"file","file":{"file_data":"` + img2 + `"}}]}]}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			content := readShardContent([]byte(tc.body))
			assert.Equal(t, tc.wantLen, content.len())
			assert.Len(t, content.build(), tc.wantLen)
		})
	}
}

func TestShardContentReplacesOnlyImagePositions(t *testing.T) {
	body := []byte(`{"messages":[{"content":[{"text":"x"},{"image_url":"text"}]}]}`)
	want := `[{"content":[{"text":"x"},{"image_url":"` + imagePlaceholder("text") + `"}]}]`
	assert.Equal(t, want, readShardContent(body).build())
	assert.Equal(t, len(want), readShardContent(body).len())
}

func TestShardContentReplacesTwoImages(t *testing.T) {
	body := []byte(`{"messages":[{"content":[{"image_url":"a"},{"text":"t"},{"image_url":"b"}]}]}`)
	want := `[{"content":[{"image_url":"` + imagePlaceholder("a") + `"},{"text":"t"},` +
		`{"image_url":"` + imagePlaceholder("b") + `"}]}]`
	assert.Equal(t, want, readShardContent(body).build())
}

// The estimate stays linear in the number of images.
func TestShardContentLenManyImages(t *testing.T) {
	const n = 50_000
	var b strings.Builder
	b.WriteString(`{"messages":[{"content":[`)
	for i := range n {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"image_url":"%d"}`, i)
	}
	b.WriteString(`]}]}`)
	body := []byte(b.String())

	messagesLen := len(gjson.GetBytes(body, "messages").Raw)
	imageRawLen := 0
	for i := range n {
		imageRawLen += len(strconv.Itoa(i)) + 2
	}
	allocs := testing.AllocsPerRun(1, func() {
		assert.Equal(t, messagesLen-imageRawLen+n*(constants.ImageEmbeddingTokens*constants.ShardKeyCharsPerToken+2),
			readShardContent(body).len())
	})
	assert.Less(t, allocs, float64(n))
}

// Image paths can return overlapping tokens in malformed JSON. Only one of them is replaced.
func TestShardContentOverlappingImages(t *testing.T) {
	part := `{"image_url":{)"source":{"z":0"}")"a":0,"b"source":{"data"url":"WWW"}}}`
	content := readShardContent([]byte(`{"messages":[{"role":"user","content":[` + part + `]}]}`))
	assert.Len(t, content.images, 1)
	assert.Len(t, content.build(), content.len())
}
