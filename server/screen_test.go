package main

import (
	"bytes"
	"image"
	"image/jpeg"
	"testing"
	"time"
)

func pktOf(key bool, n byte) []byte {
	p := make([]byte, 17)
	copy(p, "NRF1")
	if key {
		p[4] = 1
	}
	p[16] = n
	return p
}

func TestScreenRelay(t *testing.T) {
	h := NewHub()
	info, _ := h.StartSession("dev", "medium", "nicolaj")
	sid := info["id"].(string)

	// erster Zuschauer, noch kein Bild: Vollbild anfordern
	v1, replay, needKey, ok := h.AddViewer("dev", sid)
	if !ok || len(replay) != 0 || !needKey {
		t.Fatalf("erster Zuschauer: %v %d %v", ok, len(replay), needKey)
	}
	h.PushFrame("dev", sid, pktOf(false, 1), false, 0, 0) // Änderung ohne Vollbild: nicht an v1
	select {
	case <-v1.ch:
		t.Fatal("Änderung ohne Vollbild zugestellt")
	default:
	}
	h.PushFrame("dev", sid, pktOf(true, 2), true, 800, 600)
	h.PushFrame("dev", sid, pktOf(false, 3), false, 0, 0)
	if p := <-v1.ch; p[16] != 2 {
		t.Fatal("Vollbild fehlt")
	}
	if p := <-v1.ch; p[16] != 3 {
		t.Fatal("Änderung fehlt")
	}
	// zweiter Zuschauer bekommt Vollbild + Änderungen sofort
	_, replay, needKey, _ = h.AddViewer("dev", sid)
	if len(replay) != 2 || replay[0][16] != 2 || replay[1][16] != 3 || needKey {
		t.Fatalf("Wiedergabe: %d Pakete, needKey %v", len(replay), needKey)
	}
	if s := h.Session("dev"); s["w"] != 800 || s["state"] != "active" {
		t.Fatalf("Sitzung: %v", s)
	}
	// Zuschauer, der nicht liest: nach kurzer Wartezeit übersprungen, Vollbild wird angefordert
	h.RemoveViewer("dev", v1)
	start := time.Now()
	var wantKey bool
	for i := 0; i < 8; i++ {
		_, _, wk := h.PushFrame("dev", sid, pktOf(false, byte(10+i)), false, 0, 0)
		wantKey = wantKey || wk
	}
	if !wantKey || time.Since(start) > 5*time.Second {
		t.Fatalf("langsamer Zuschauer: wantKey %v nach %v", wantKey, time.Since(start))
	}
	// Sitzung beendet: Push meldet das, kein Absturz bei wartenden Zuschauern
	h.EndSession("dev", sid)
	if ok, _, _ := h.PushFrame("dev", sid, pktOf(true, 1), true, 0, 0); ok {
		t.Fatal("beendete Sitzung angenommen")
	}
}

func TestFramePacketLegacyJPEG(t *testing.T) {
	var b bytes.Buffer
	jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 320, 200)), nil)
	pkt, key, w, h, err := framePacket(b.Bytes(), "image/jpeg")
	if err != nil || !key || w != 320 || h != 200 || len(pkt) != 32+b.Len() || string(pkt[:4]) != "NRF1" {
		t.Fatalf("altes JPEG: %v %v %dx%d", err, key, w, h)
	}
	if _, _, _, _, err := framePacket([]byte("kaputt"), "application/x-nrmm-frame"); err == nil {
		t.Fatal("kaputtes Paket angenommen")
	}
	if !validMonitor(`\\.\DISPLAY2`) || !validMonitor("all") || validMonitor("") || validMonitor("a\x00b") {
		t.Fatal("validMonitor")
	}
}
