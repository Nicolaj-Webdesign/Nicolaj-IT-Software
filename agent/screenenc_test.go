package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"math/rand"
	"testing"
	"time"
)

// viewer baut das Bild aus den Paketen wieder zusammen – so wie es der Browser macht.
type viewer struct {
	w, h int
	pix  []byte // RGBA
	key  bool
}

func (v *viewer) apply(t testing.TB, pkt []byte) (flags byte, rects int) {
	t.Helper()
	le := binary.LittleEndian
	if len(pkt) < 16 || string(pkt[:4]) != pktMagic {
		t.Fatal("kein Paket")
	}
	flags = pkt[4]
	w, h, n := int(le.Uint16(pkt[6:])), int(le.Uint16(pkt[8:])), int(le.Uint16(pkt[10:]))
	if flags&pktKey != 0 {
		v.w, v.h, v.pix, v.key = w, h, make([]byte, w*h*4), true
	}
	if !v.key {
		t.Fatal("Änderung ohne Vollbild davor")
	}
	off := 16
	for i := 0; i < n; i++ {
		x, y, rw, rh := int(le.Uint16(pkt[off:])), int(le.Uint16(pkt[off+2:])), int(le.Uint16(pkt[off+4:])), int(le.Uint16(pkt[off+6:]))
		l := int(le.Uint32(pkt[off+12:]))
		img, err := jpeg.Decode(bytes.NewReader(pkt[off+16 : off+16+l]))
		if err != nil {
			t.Fatal(err)
		}
		if b := img.Bounds(); b.Dx() != rw || b.Dy() != rh || x+rw > w || y+rh > h {
			t.Fatalf("Rechteck passt nicht: %d,%d %dx%d (Bild %dx%d)", x, y, rw, rh, b.Dx(), b.Dy())
		}
		for yy := 0; yy < rh; yy++ {
			for xx := 0; xx < rw; xx++ {
				r, g, b, _ := img.At(xx, yy).RGBA()
				p := v.pix[((y+yy)*w+x+xx)*4:]
				p[0], p[1], p[2], p[3] = uint8(r>>8), uint8(g>>8), uint8(b>>8), 255
			}
		}
		off += 16 + l
	}
	if off != len(pkt) {
		t.Fatal("Paketlänge stimmt nicht")
	}
	return flags, n
}

// meanErr: mittlere Abweichung zwischen Aufnahme (BGRA) und Zuschauerbild (RGBA).
func (v *viewer) meanErr(src []byte) float64 {
	var sum, n float64
	for i := 0; i+3 < len(src); i += 4 {
		for c, s := range [3]int{2, 1, 0} {
			d := float64(src[i+s]) - float64(v.pix[i+c])
			if d < 0 {
				d = -d
			}
			sum += d
			n++
		}
	}
	return sum / n
}

// testScreen: Desktop mit Fenster, „Text“ und einem Bild.
func testScreen(w, h int, seed int64) []byte {
	b := make([]byte, w*h*4)
	r := rand.New(rand.NewSource(seed))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			p := b[(y*w+x)*4:]
			p[0], p[1], p[2], p[3] = uint8(140), uint8(60+y*60/h), uint8(30+x*40/w), 255
		}
	}
	rectFill(b, w, 100, 80, w-200, h-160, [3]byte{248, 248, 250})
	for i := 0; i < 30; i++ {
		rectFill(b, w, 140, 120+i*22, 140+200+r.Intn(500), 130+i*22, [3]byte{60, 60, 70})
	}
	return b
}

func rectFill(b []byte, w, x0, y0, x1, y1 int, c [3]byte) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			p := b[(y*w+x)*4:]
			p[0], p[1], p[2] = c[2], c[1], c[0]
		}
	}
}

func TestScreenEncoderDeltas(t *testing.T) {
	const w, h = 1366, 768 // krumme Breite: letzte Kachel ist schmaler
	p := presetFor("medium")
	e := newScreenEncoder(w, h, 1)
	v := &viewer{}
	cur := testScreen(w, h, 1)
	now := time.Now()

	pkt := e.next(cur, p, false, now) // erstes Bild: immer Vollbild
	if f, _ := v.apply(t, pkt); f&pktKey == 0 || v.w != w || v.h != h {
		t.Fatal("erstes Paket ist kein Vollbild")
	}
	if e.next(cur, p, false, now) != nil {
		t.Fatal("ohne Änderung darf nichts kommen")
	}
	full := len(pkt)

	// kleine Änderung (Tippen): winziges Paket, gleich scharf
	rectFill(cur, w, 300, 300, 340, 316, [3]byte{200, 30, 30})
	pkt = e.next(cur, p, false, now.Add(40*time.Millisecond))
	if f, n := v.apply(t, pkt); f != 0 || n != 1 || len(pkt) > full/20 {
		t.Fatalf("kleine Änderung: %d Rechtecke, %d Bytes (Vollbild %d)", n, len(pkt), full)
	}
	if e.hasSoft {
		t.Fatal("kleine Änderung sollte sofort scharf sein")
	}

	// große Änderung (Scrollen): erst Bewegungsqualität, dann nachschärfen
	cur2 := testScreen(w, h, 2)
	copy(cur, cur2)
	pkt = e.next(cur, p, false, now.Add(80*time.Millisecond))
	v.apply(t, pkt)
	if !e.hasSoft {
		t.Fatal("große Änderung sollte nachgeschärft werden")
	}
	soft := v.meanErr(cur)
	if e.next(cur, p, false, now.Add(200*time.Millisecond)) != nil {
		t.Fatal("zu früh nachgeschärft")
	}
	pkt = e.next(cur, p, false, now.Add(80*time.Millisecond+sharpWait))
	if f, _ := v.apply(t, pkt); f != pktSharp {
		t.Fatal("kein Nachschärfen")
	}
	sharp := v.meanErr(cur)
	if sharp >= soft || sharp > 2.5 {
		t.Fatalf("nach dem Schärfen nicht besser: vorher %.2f, nachher %.2f", soft, sharp)
	}
	if e.next(cur, p, false, now.Add(2*time.Second)) != nil {
		t.Fatal("nach dem Schärfen sollte Ruhe sein")
	}
	// Keyframe auf Wunsch
	if f, _ := v.apply(t, e.next(cur, p, true, now.Add(3*time.Second))); f&pktKey == 0 {
		t.Fatal("kein Vollbild auf Anfrage")
	}
}

func TestScreenEncoderHalfScale(t *testing.T) {
	const w, h = 2560, 1440
	e := newScreenEncoder(w, h, 2)
	v := &viewer{}
	cur := testScreen(w, h, 3)
	v.apply(t, e.next(cur, presetFor("low"), false, time.Now()))
	if v.w != 1280 || v.h != 720 {
		t.Fatalf("halbe Größe: %dx%d", v.w, v.h)
	}
	rectFill(cur, w, 501, 333, 777, 401, [3]byte{0, 200, 0})
	v.apply(t, e.next(cur, presetFor("low"), false, time.Now()))
}

func TestMergeTiles(t *testing.T) {
	tw, th := 10, 6
	mask := make([]bool, tw*th)
	for _, i := range []int{11, 12, 21, 22, 31, 32, 47} { // 2×3-Block + Einzelkachel
		mask[i] = true
	}
	rs := mergeTiles(mask, tw, th, 300, 180)
	if len(rs) != 2 {
		t.Fatalf("erwartet 2 Rechtecke, %d: %+v", len(rs), rs)
	}
	cover := make([]bool, tw*th)
	for _, r := range rs {
		for y := r.Y / tileSize; y < (r.Y+r.H+tileSize-1)/tileSize; y++ {
			for x := r.X / tileSize; x < (r.X+r.W+tileSize-1)/tileSize; x++ {
				cover[y*tw+x] = true
			}
		}
	}
	for i := range mask {
		if mask[i] && !cover[i] {
			t.Fatalf("Kachel %d nicht abgedeckt", i)
		}
	}
	// verstreut → Zeilenbänder
	for i := range mask {
		mask[i] = i%2 == 0
	}
	if rs := mergeTiles(mask, tw, th, 300, 180); len(rs) > 6 {
		t.Fatalf("verstreute Kacheln: %d Rechtecke", len(rs))
	}
}

func TestPickArea(t *testing.T) {
	mons := sortMonitors([]monitorInfo{{ID: "B", X: 1920, W: 1280, H: 1024}, {ID: "A", W: 1920, H: 1080, Primary: true}})
	virt := screenArea{0, 0, 3200, 1080}
	if a, id := pickArea(mons, virt, ""); id != "A" || a.W != 1920 {
		t.Fatalf("Standard sollte der Hauptbildschirm sein: %s", id)
	}
	if a, id := pickArea(mons, virt, "B"); id != "B" || a.X != 1920 {
		t.Fatalf("Monitor B: %s %+v", id, a)
	}
	if a, id := pickArea(mons, virt, "all"); id != "all" || a != virt {
		t.Fatal("alle")
	}
	if _, id := pickArea(mons, virt, "weg"); id != "A" {
		t.Fatal("unbekannter Monitor → Hauptbildschirm")
	}
	if monitorName("Generic PnP Monitor") != "" || monitorName("DELL P2419H") != "DELL P2419H" {
		t.Fatal("monitorName")
	}
}

func BenchmarkKeyframe1080p(b *testing.B) {
	cur := testScreen(1920, 1080, 1)
	e := newScreenEncoder(1920, 1080, 1)
	for i := 0; i < b.N; i++ {
		b.SetBytes(int64(len(e.next(cur, presetFor("high"), true, time.Now()))))
	}
}

func BenchmarkTyping1080p(b *testing.B) {
	cur := testScreen(1920, 1080, 1)
	e := newScreenEncoder(1920, 1080, 1)
	e.next(cur, presetFor("high"), true, time.Now())
	for i := 0; i < b.N; i++ {
		rectFill(cur, 1920, 400+i%600, 500, 410+i%600, 516, [3]byte{byte(i), 0, 0})
		e.next(cur, presetFor("high"), false, time.Now())
	}
}

func BenchmarkScroll1080p(b *testing.B) {
	a, c := testScreen(1920, 1080, 1), testScreen(1920, 1080, 2)
	e := newScreenEncoder(1920, 1080, 1)
	e.next(a, presetFor("high"), true, time.Now())
	for i := 0; i < b.N; i++ {
		f := a
		if i%2 == 0 {
			f = c
		}
		e.next(f, presetFor("high"), false, time.Now())
	}
}

var _ = image.Rect
