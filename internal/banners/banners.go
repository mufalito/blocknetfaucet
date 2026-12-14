package banners

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
)

const (
	SlotTop     = "top"
	SlotGrid    = "grid"
	SlotSidebar = "sidebar"
	SlotBottom  = "bottom"
	SlotAuto    = "auto"
)

var SlotLabels = map[string]string{
	SlotTop:     "top strip",
	SlotGrid:    "homepage grid",
	SlotSidebar: "sidebar",
	SlotBottom:  "bottom billboard",
}

// ValidSlot reports whether s is "auto" or one of the four concrete slots.
func ValidSlot(s string) bool {
	if s == SlotAuto {
		return true
	}
	_, ok := SlotLabels[s]
	return ok
}

// ImageSize extracts pixel dimensions from PNG, GIF, WebP, or JPEG headers.
// Returns (0, 0, false) if unrecognized or truncated.
func ImageSize(data []byte) (int, int, bool) {
	// PNG
	if len(data) >= 24 &&
		bytes.Equal(data[:8], []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}) {
		w := int(binary.BigEndian.Uint32(data[16:20]))
		h := int(binary.BigEndian.Uint32(data[20:24]))
		if w > 0 && h > 0 {
			return w, h, true
		}
		return 0, 0, false
	}

	// GIF87a / GIF89a
	if len(data) >= 10 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		w := int(binary.LittleEndian.Uint16(data[6:8]))
		h := int(binary.LittleEndian.Uint16(data[8:10]))
		if w > 0 && h > 0 {
			return w, h, true
		}
		return 0, 0, false
	}

	// WebP (RIFF....WEBP)
	if len(data) >= 30 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		fourcc := string(data[12:16])
		switch fourcc {
		case "VP8X":
			w := int(uint32(data[24])|uint32(data[25])<<8|uint32(data[26])<<16) + 1
			h := int(uint32(data[27])|uint32(data[28])<<8|uint32(data[29])<<16) + 1
			return w, h, true
		case "VP8 ":
			w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
			h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
			if w > 0 && h > 0 {
				return w, h, true
			}
		case "VP8L":
			b0, b1, b2, b3 := data[21], data[22], data[23], data[24]
			w := (int(b0) | (int(b1&0x3f) << 8)) + 1
			h := ((int(b1) >> 6) | (int(b2) << 2) | (int(b3&0x0f) << 10)) + 1
			return w, h, true
		}
		return 0, 0, false
	}

	// JPEG: scan for SOF markers (skipping DHT/JPG/DAC: C4/C8/CC).
	if len(data) >= 4 && data[0] == 0xff && data[1] == 0xd8 {
		i := 2
		for i+9 < len(data) {
			if data[i] != 0xff {
				i++
				continue
			}
			marker := data[i+1]
			if marker == 0xd8 || marker == 0xd9 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
				i += 2
				continue
			}
			segLen := int(binary.BigEndian.Uint16(data[i+2 : i+4]))
			if segLen < 2 {
				return 0, 0, false
			}
			if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
				h := int(binary.BigEndian.Uint16(data[i+5 : i+7]))
				w := int(binary.BigEndian.Uint16(data[i+7 : i+9]))
				if w > 0 && h > 0 {
					return w, h, true
				}
				return 0, 0, false
			}
			i += 2 + segLen
		}
	}

	return 0, 0, false
}

// SlotFromDims computes the default slot from pixel dimensions.
func SlotFromDims(width, height *int) string {
	if width == nil || height == nil || *width <= 0 || *height <= 0 {
		return SlotGrid
	}
	aspect := float64(*width) / float64(*height)
	if aspect >= 3.0 {
		if *width >= 900 {
			return SlotBottom
		}
		return SlotTop
	}
	if aspect < 0.75 {
		return SlotSidebar
	}
	return SlotGrid
}

// EffectiveSlot returns the admin-selected slot when concrete, else derived from shape.
func EffectiveSlot(slot string, width, height *int) string {
	if _, ok := SlotLabels[slot]; ok {
		return slot
	}
	return SlotFromDims(width, height)
}

var staticMediaByExt = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".svg":  "image/svg+xml",
}

// StaticMediaType returns the MIME type for a static banner file extension.
func StaticMediaType(filename string) string {
	if ct, ok := staticMediaByExt[strings.ToLower(filepath.Ext(filename))]; ok {
		return ct
	}
	return "application/octet-stream"
}

// SniffImageMedia identifies an image MIME type from magic bytes and an
// optional upstream Content-Type header. Returns "" if unsupported.
func SniffImageMedia(buf []byte, upstreamCT string) string {
	if len(buf) >= 4 && bytes.Equal(buf[:4], []byte{0x89, 'P', 'N', 'G'}) {
		return "image/png"
	}
	if len(buf) >= 3 && buf[0] == 0xff && buf[1] == 0xd8 && buf[2] == 0xff {
		return "image/jpeg"
	}
	if len(buf) >= 6 && (bytes.Equal(buf[:6], []byte("GIF87a")) || bytes.Equal(buf[:6], []byte("GIF89a"))) {
		return "image/gif"
	}
	if len(buf) >= 12 && bytes.Equal(buf[:4], []byte("RIFF")) && bytes.Equal(buf[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	ct := strings.TrimSpace(strings.Split(upstreamCT, ";")[0])
	headLen := len(buf)
	if headLen > 512 {
		headLen = 512
	}
	if strings.EqualFold(ct, "image/svg+xml") || strings.Contains(strings.ToLower(string(buf[:headLen])), "<svg") {
		return "image/svg+xml"
	}
	if strings.HasPrefix(strings.ToLower(ct), "image/") {
		return ct
	}
	return ""
}

// ResolveStaticFile confines a "/static/..." URL path strictly inside staticDir
// and verifies it points to a regular file (blocking path traversal and symlinks
// escaping staticDir).
func ResolveStaticFile(staticDir, urlPath string) (string, bool) {
	if !strings.HasPrefix(urlPath, "/static/") {
		return "", false
	}
	baseAbs, err := filepath.Abs(staticDir)
	if err != nil {
		return "", false
	}
	relPath := strings.TrimPrefix(urlPath, "/static/")
	target := filepath.Join(baseAbs, filepath.FromSlash(relPath))
	rel, err := filepath.Rel(baseAbs, target)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", false
	}
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		return "", false
	}
	// Resolve symlinks to ensure target doesn't escape baseAbs.
	realBase, err := filepath.EvalSymlinks(baseAbs)
	if err == nil {
		realTarget, err := filepath.EvalSymlinks(target)
		if err != nil {
			return "", false
		}
		realRel, err := filepath.Rel(realBase, realTarget)
		if err != nil || strings.HasPrefix(realRel, "..") || filepath.IsAbs(realRel) {
			return "", false
		}
	}
	return target, true
}
