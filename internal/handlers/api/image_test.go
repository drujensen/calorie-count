package api

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func TestScaledDimensions(t *testing.T) {
	tests := []struct {
		name          string
		width, height int
		maxDim        int
		wantW, wantH  int
	}{
		{"wide image", 4000, 2000, 1024, 1024, 512},
		{"tall image", 2000, 4000, 1024, 512, 1024},
		{"square image", 2048, 2048, 1024, 1024, 1024},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotW, gotH := scaledDimensions(tt.width, tt.height, tt.maxDim)
			if gotW != tt.wantW || gotH != tt.wantH {
				t.Errorf("scaledDimensions(%d, %d, %d) = (%d, %d), want (%d, %d)",
					tt.width, tt.height, tt.maxDim, gotW, gotH, tt.wantW, tt.wantH)
			}
		})
	}
}

func TestDownscaleImage(t *testing.T) {
	tests := []struct {
		name          string
		width, height int
		wantResized   bool
	}{
		{"oversized image gets resized", 2000, 1500, true},
		{"small image passes through unchanged", 400, 300, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := encodeTestJPEG(t, tt.width, tt.height)

			got, mimeType := downscaleImage(original, "image/jpeg")

			if tt.wantResized {
				if mimeType != "image/jpeg" {
					t.Errorf("mimeType = %q, want image/jpeg", mimeType)
				}
				decoded, _, err := image.Decode(bytes.NewReader(got))
				if err != nil {
					t.Fatalf("decoding resized image: %v", err)
				}
				b := decoded.Bounds()
				if b.Dx() > maxImageDimension || b.Dy() > maxImageDimension {
					t.Errorf("resized dimensions %dx%d exceed max %d", b.Dx(), b.Dy(), maxImageDimension)
				}
			} else if !bytes.Equal(got, original) {
				t.Errorf("expected small image to pass through unchanged")
			}
		})
	}
}

func TestDownscaleImage_UndecodableInput_ReturnsOriginal(t *testing.T) {
	garbage := []byte("not an image")

	got, mimeType := downscaleImage(garbage, "image/jpeg")

	if !bytes.Equal(got, garbage) {
		t.Errorf("expected undecodable input to pass through unchanged")
	}
	if mimeType != "image/jpeg" {
		t.Errorf("mimeType = %q, want image/jpeg", mimeType)
	}
}

// encodeTestJPEG builds a solid-color JPEG of the given dimensions for use as test input.
func encodeTestJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encoding test JPEG: %v", err)
	}
	return buf.Bytes()
}
