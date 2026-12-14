package banners

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func makePNGHeader(w, h uint32) []byte {
	buf := make([]byte, 24)
	copy(buf[:8], []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	binary.BigEndian.PutUint32(buf[16:20], w)
	binary.BigEndian.PutUint32(buf[20:24], h)
	return buf
}

func TestImageSizeAndSlots(t *testing.T) {
	w, h, ok := ImageSize(makePNGHeader(970, 90))
	if !ok || w != 970 || h != 90 {
		t.Fatalf("PNG size = (%d,%d,%v), want (970,90,true)", w, h, ok)
	}
	if slot := EffectiveSlot(SlotAuto, &w, &h); slot != SlotBottom {
		t.Errorf("970x90 slot = %q, want bottom", slot)
	}

	w2, h2 := 728, 90
	if slot := EffectiveSlot(SlotAuto, &w2, &h2); slot != SlotTop {
		t.Errorf("728x90 slot = %q, want top", slot)
	}
	if slot := EffectiveSlot(SlotSidebar, &w2, &h2); slot != SlotSidebar {
		t.Errorf("manual override slot = %q, want sidebar", slot)
	}

	w3, h3 := 160, 600
	if slot := EffectiveSlot(SlotAuto, &w3, &h3); slot != SlotSidebar {
		t.Errorf("160x600 slot = %q, want sidebar", slot)
	}
	if slot := EffectiveSlot(SlotAuto, nil, nil); slot != SlotGrid {
		t.Errorf("nil dims slot = %q, want grid", slot)
	}
}

func TestResolveStaticFileConfinesTraversal(t *testing.T) {
	dir := t.TempDir()
	okFile := filepath.Join(dir, "ad.png")
	if err := os.WriteFile(okFile, makePNGHeader(10, 10), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolveStaticFile(dir, "/static/ad.png"); !ok || got != okFile {
		t.Fatalf("expected valid static file, got (%q, %v)", got, ok)
	}
	if _, ok := ResolveStaticFile(dir, "/static/../etc/passwd"); ok {
		t.Fatal("path traversal must be blocked")
	}
}
