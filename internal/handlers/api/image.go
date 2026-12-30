package api

import (
	"bytes"
	"image"
	_ "image/gif" // register GIF decoder
	"image/jpeg"
	_ "image/png" // register PNG decoder
	"log/slog"

	"golang.org/x/image/draw"
)

// maxImageDimension caps the longest edge of a photo sent to the vision
// model. Phone cameras routinely produce photos several thousand pixels on
// a side; feeding that much resolution into the model multiplies the
// number of image tokens it has to process (and therefore prefill
// latency) without improving food-recognition accuracy.
const maxImageDimension = 1024

// resizedJPEGQuality is used when re-encoding a downscaled photo.
const resizedJPEGQuality = 85

// downscaleImage decodes an uploaded photo and, if its longest edge
// exceeds maxImageDimension, resizes it down and re-encodes it as JPEG.
// An image that's already small enough, or that fails to decode, is
// returned unchanged (with mimeType as given) — a bad or unusual upload
// should never block logging, it just skips the resize.
func downscaleImage(data []byte, mimeType string) ([]byte, string) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		slog.Warn("could not decode photo for resizing, sending as-is", "error", err)
		return data, mimeType
	}

	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if width <= maxImageDimension && height <= maxImageDimension {
		return data, mimeType
	}

	newWidth, newHeight := scaledDimensions(width, height, maxImageDimension)
	dst := image.NewRGBA(image.Rect(0, 0, newWidth, newHeight))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, bounds, draw.Over, nil)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: resizedJPEGQuality}); err != nil {
		slog.Warn("could not re-encode resized photo, sending original", "error", err)
		return data, mimeType
	}
	return buf.Bytes(), "image/jpeg"
}

// scaledDimensions returns width/height scaled down so the longer side
// equals maxDim, preserving aspect ratio.
func scaledDimensions(width, height, maxDim int) (int, int) {
	if width >= height {
		return maxDim, height * maxDim / width
	}
	return width * maxDim / height, maxDim
}
