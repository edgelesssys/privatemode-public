// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package mutators

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/persist"
	"github.com/tidwall/gjson"
)

// Image formats as named in Privatemode's documentation.
const (
	imageFormatPNG      = "png"
	imageFormatJPEG     = "jpeg"
	imageFormatGIF      = "gif"
	imageFormatWEBP     = "webp"
	imageFormatTIFF     = "tiff"
	imageFormatBMP      = "bmp"
	imageFormatJPEG2000 = "jpeg2000"
	imageFormatAVIF     = "avif"
	imageFormatPPM      = "ppm"
	imageFormatPCX      = "pcx"
	// imageFormatUnknown covers TGA, which has no signature, and every format vLLM rejects.
	imageFormatUnknown = "unknown"
)

// supportedImageFormats remain accepted after the deprecated formats are removed.
var supportedImageFormats = []string{imageFormatPNG, imageFormatJPEG, imageFormatGIF, imageFormatWEBP}

// imageSniffBytes is the number of leading bytes [sniffImageFormat] inspects.
const imageSniffBytes = 12

// DeprecatedImageFormatLogger returns a [forwarder.RequestMutator] that logs requests carrying
// images in a format other than [supportedImageFormats]. The request is left unchanged.
func DeprecatedImageFormatLogger(log *slog.Logger) forwarder.RequestMutator {
	return func(r *http.Request) error {
		body, err := persist.ReadBodyUnlimited(r)
		if err != nil {
			return fmt.Errorf("reading request body: %w", err)
		}
		messages := gjson.GetBytes(body, "messages").Raw
		if messages == "" {
			return nil
		}

		var formats []string
		for _, query := range imageDataQueries {
			gjson.Get(messages, query).ForEach(func(_, res gjson.Result) bool {
				if res.Type != gjson.String {
					return true
				}
				format := sniffImageFormat(imagePrefix(res.Str))
				if !slices.Contains(supportedImageFormats, format) && !slices.Contains(formats, format) {
					formats = append(formats, format)
				}
				return true
			})
		}
		if len(formats) > 0 {
			log.InfoContext(r.Context(), "Request uses deprecated image formats",
				"requestedModel", gjson.GetBytes(body, "model").String(), "formats", formats)
		}
		return nil
	}
}

// imagePrefix returns the leading bytes of an image given as a base64 data URL or as plain base64.
func imagePrefix(image string) []byte {
	if len(image) >= 5 && strings.EqualFold(image[:5], "data:") {
		_, payload, ok := strings.Cut(image, ",")
		if !ok {
			return nil
		}
		image = payload
	}
	encoded := image[:min(len(image), base64.StdEncoding.EncodedLen(imageSniffBytes))]
	prefix := make([]byte, imageSniffBytes)
	// A decode error still returns the bytes decoded before it.
	n, _ := base64.StdEncoding.Decode(prefix, []byte(encoded))
	return prefix[:n]
}

// sniffImageFormat identifies an image's format by the signatures Pillow checks.
func sniffImageFormat(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return imageFormatPNG
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return imageFormatJPEG
	case bytes.HasPrefix(b, []byte("GIF87a")), bytes.HasPrefix(b, []byte("GIF89a")):
		return imageFormatGIF
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return imageFormatWEBP
	case bytes.HasPrefix(b, []byte("II*\x00")), bytes.HasPrefix(b, []byte("MM\x00*")),
		bytes.HasPrefix(b, []byte("II+\x00")), bytes.HasPrefix(b, []byte("MM\x00+")):
		return imageFormatTIFF
	case bytes.HasPrefix(b, []byte("BM")):
		return imageFormatBMP
	case bytes.HasPrefix(b, []byte("\x00\x00\x00\x0cjP  \r\n\x87\n")), bytes.HasPrefix(b, []byte("\xff\x4f\xff\x51")):
		return imageFormatJPEG2000
	case len(b) >= 12 && string(b[4:8]) == "ftyp" &&
		slices.Contains([]string{"avif", "avis", "mif1", "msf1"}, string(b[8:12])):
		return imageFormatAVIF
	case len(b) >= 2 && b[0] == 'P' && bytes.IndexByte([]byte("123456"), b[1]) >= 0:
		return imageFormatPPM
	case len(b) >= 2 && b[0] == 0x0a && bytes.IndexByte([]byte{0, 2, 3, 5}, b[1]) >= 0:
		return imageFormatPCX
	default:
		return imageFormatUnknown
	}
}
