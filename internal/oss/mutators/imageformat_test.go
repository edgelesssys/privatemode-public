// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package mutators

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// imageSignatures holds a minimal header per format, padded where the signature needs it.
var imageSignatures = map[string]string{
	imageFormatPNG:      "\x89PNG\r\n\x1a\n\x00\x00\x00\x0d",
	imageFormatJPEG:     "\xff\xd8\xff\xe0\x00\x10JFIF",
	imageFormatGIF:      "GIF89a\x01\x00\x01\x00",
	imageFormatWEBP:     "RIFF\x24\x00\x00\x00WEBPVP8 ",
	imageFormatTIFF:     "II*\x00\x08\x00\x00\x00",
	imageFormatBMP:      "BM\x3a\x00\x00\x00\x00\x00",
	imageFormatJPEG2000: "\x00\x00\x00\x0cjP  \r\n\x87\n",
	imageFormatAVIF:     "\x00\x00\x00\x1cftypavif",
	imageFormatPPM:      "P6\n1 1\n255\n",
	imageFormatPCX:      "\x0a\x05\x01\x08\x00\x00",
	imageFormatUnknown:  "\x00\x00\x02\x00\x00\x00", // TGA
}

func TestSniffImageFormat(t *testing.T) {
	for want, header := range imageSignatures {
		t.Run(want, func(t *testing.T) {
			assert.Equal(t, want, sniffImageFormat([]byte(header)))
		})
	}
	for name, header := range map[string]string{
		"big-endian tiff": "MM\x00*\x00\x00\x00\x08",
		"bigtiff":         "II+\x00\x08\x00\x00\x00",
		"j2k codestream":  "\xff\x4f\xff\x51\x00\x2f",
		"avif sequence":   "\x00\x00\x00\x1cftypavis",
	} {
		t.Run(name, func(t *testing.T) {
			assert.NotEqual(t, imageFormatUnknown, sniffImageFormat([]byte(header)))
		})
	}
	assert.Equal(t, imageFormatUnknown, sniffImageFormat(nil))
	assert.Equal(t, imageFormatUnknown, sniffImageFormat([]byte("RIFF")))
}

func TestImagePrefix(t *testing.T) {
	png := imageSignatures[imageFormatPNG] + "rest of the image"
	encoded := base64.StdEncoding.EncodeToString([]byte(png))
	for name, image := range map[string]string{
		"data url":             "data:image/png;base64," + encoded,
		"upper-case data url":  "DATA:image/jpeg;base64," + encoded,
		"plain base64":         encoded,
		"short image":          base64.StdEncoding.EncodeToString([]byte(png[:8])),
		"invalid base64 after": encoded[:12] + "!!!!",
	} {
		t.Run(name, func(t *testing.T) {
			prefix := imagePrefix(image)
			require.NotEmpty(t, prefix)
			assert.True(t, strings.HasPrefix(png, string(prefix)))
			assert.Equal(t, imageFormatPNG, sniffImageFormat(prefix))
		})
	}
	assert.Empty(t, imagePrefix("data:image/png;base64"))
}

func TestDeprecatedImageFormatLogger(t *testing.T) {
	data := func(format string) string {
		return base64.StdEncoding.EncodeToString([]byte(imageSignatures[format] + "payload"))
	}
	openAIImage := func(format string) string {
		return fmt.Sprintf(`{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}`, data(format))
	}
	anthropicImage := func(format string) string {
		return fmt.Sprintf(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}`, data(format))
	}
	for name, tc := range map[string]struct {
		content string
		want    string
	}{
		"no images":           {content: `"hello"`},
		"supported formats":   {content: fmt.Sprintf(`[%s,%s,%s,%s]`, openAIImage(imageFormatPNG), openAIImage(imageFormatJPEG), anthropicImage(imageFormatGIF), anthropicImage(imageFormatWEBP))},
		"openai tiff":         {content: fmt.Sprintf(`[%s]`, openAIImage(imageFormatTIFF)), want: "[tiff]"},
		"openai string form":  {content: fmt.Sprintf(`[{"type":"image_url","image_url":"data:image/bmp;base64,%s"}]`, data(imageFormatBMP)), want: "[bmp]"},
		"anthropic avif":      {content: fmt.Sprintf(`[%s]`, anthropicImage(imageFormatAVIF)), want: "[avif]"},
		"anthropic tool":      {content: fmt.Sprintf(`[{"type":"tool_result","content":[%s]}]`, anthropicImage(imageFormatPCX)), want: "[pcx]"},
		"distinct formats":    {content: fmt.Sprintf(`[%s,%s,%s,%s]`, openAIImage(imageFormatPNG), openAIImage(imageFormatTIFF), openAIImage(imageFormatTIFF), openAIImage(imageFormatUnknown)), want: "[tiff unknown]"},
		"remote url":          {content: `[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`, want: "[unknown]"},
		"null image is no-op": {content: `[{"type":"image_url","image_url":null,"uuid":"x"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			body := fmt.Sprintf(`{"model":"some-model","messages":[{"role":"user","content":%s}]}`, tc.content)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

			require.NoError(t, DeprecatedImageFormatLogger(log)(req))

			if tc.want == "" {
				assert.Empty(t, logs.String())
				return
			}
			assert.Contains(t, logs.String(), "requestedModel=some-model")
			assert.Contains(t, logs.String(), tc.want)
			assert.NotContains(t, logs.String(), "payload")
		})
	}
}
