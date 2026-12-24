package main

// Bildschirmübertragung: Es werden nur die Bereiche gesendet, die sich geändert haben (Kacheln
// von 32×32 Pixeln, zu Rechtecken zusammengefasst). Große Änderungen (Scrollen, Videos) gehen
// etwas stärker komprimiert raus, damit es flüssig bleibt; sobald Ruhe ist, werden genau diese
// Stellen in hoher Qualität nachgeschärft. Mehrere Prozessorkerne kodieren gleichzeitig.
//
// Paketformat (Little Endian), wird vom Server unverändert an den Browser weitergereicht:
//
//	0  "NRF1"           4 Byte
//	4  Flags            1 Byte  (1 = Vollbild/Keyframe, 2 = Nachschärfen)
//	5  frei             1 Byte
//	6  Breite, Höhe     je 2 Byte (Pixel des übertragenen Bildes)
//	10 Anzahl Rechtecke 2 Byte
//	12 Bildnummer       4 Byte
//	16 je Rechteck: x, y, b, h (je 2 Byte), Format (1 = JPEG), 3 frei, Länge (4 Byte), Daten

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	tileSize  = 32
	pktMagic  = "NRF1"
	pktKey    = 1
	pktSharp  = 2
	fmtJPEG   = 1
	softFrac  = 0.06                   // ab diesem Anteil geänderter Fläche: erst flüssig, später scharf
	sharpWait = 350 * time.Millisecond // so lange Ruhe, dann nachschärfen
)

// screenArea: aufgenommener Bereich in Bildschirmkoordinaten.
type screenArea struct{ X, Y, W, H int }

type monitorInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	X       int    `json:"x"`
	Y       int    `json:"y"`
	W       int    `json:"w"`
	H       int    `json:"h"`
	Primary bool   `json:"primary,omitempty"`
}

type screenPreset struct {
	motionQ, sharpQ int           // JPEG-Qualität in Bewegung / scharf
	maxW            int           // breiter? dann halbe Auflösung
	interval        time.Duration // kürzester Abstand zwischen zwei Bildern
}

var screenPresets = map[string]screenPreset{
	"high":   {72, 92, 3840, 33 * time.Millisecond},
	"medium": {62, 88, 2560, 40 * time.Millisecond},
	"low":    {45, 80, 1600, 80 * time.Millisecond},
}

func presetFor(q string) screenPreset {
	if p, ok := screenPresets[q]; ok {
		return p
	}
	return screenPresets["medium"]
}

type encRect struct{ X, Y, W, H int } // in Pixeln der Aufnahme

// screenEncoder merkt sich, was der Zuschauer gerade sieht, und schickt nur Änderungen.
type screenEncoder struct {
	w, h, scale int // Aufnahmegröße; scale 2 = halbe Auflösung übertragen
	tw, th      int // Kacheln
	ref         []byte
	soft        []bool // Kacheln, die nur in Bewegungsqualität beim Zuschauer sind
	hasSoft     bool
	valid       bool
	lastChange  time.Time
	seq         uint32
	workers     int
}

func newScreenEncoder(w, h, scale int) *screenEncoder {
	if scale < 1 {
		scale = 1
	}
	tw, th := (w+tileSize-1)/tileSize, (h+tileSize-1)/tileSize
	return &screenEncoder{w: w, h: h, scale: scale, tw: tw, th: th,
		ref: make([]byte, w*h*4), soft: make([]bool, tw*th), workers: max(1, min(runtime.NumCPU(), 4))}
}

// outSize: Größe des übertragenen Bildes.
func (e *screenEncoder) outSize() (int, int) {
	return (e.w + e.scale - 1) / e.scale, (e.h + e.scale - 1) / e.scale
}

// diff markiert die Kacheln, die sich gegenüber dem zuletzt gesendeten Bild geändert haben.
func (e *screenEncoder) diff(cur []byte) (mask []bool, n int) {
	mask = make([]bool, e.tw*e.th)
	stride := e.w * 4
	for ty := 0; ty < e.th; ty++ {
		y0, y1 := ty*tileSize, min((ty+1)*tileSize, e.h)
		row := mask[ty*e.tw : (ty+1)*e.tw]
		for y := y0; y < y1; y++ {
			off := y * stride
			for tx := 0; tx < e.tw; tx++ {
				if row[tx] {
					continue
				}
				a, b := off+tx*tileSize*4, off+min((tx+1)*tileSize, e.w)*4
				if !bytes.Equal(cur[a:b], e.ref[a:b]) {
					row[tx] = true
					n++
				}
			}
		}
	}
	return mask, n
}

// mergeTiles fasst markierte Kacheln zu wenigen Rechtecken zusammen.
func mergeTiles(mask []bool, tw, th, w, h int) []encRect {
	type run struct{ x0, x1, y0, y1 int } // in Kacheln, x1/y1 exklusiv
	var done, open []run
	for ty := 0; ty < th; ty++ {
		var runs []run
		for tx := 0; tx < tw; {
			if !mask[ty*tw+tx] {
				tx++
				continue
			}
			s := tx
			for tx < tw && mask[ty*tw+tx] {
				tx++
			}
			runs = append(runs, run{s, tx, ty, ty + 1})
		}
		var next []run
		for _, r := range runs { // gleiche Spalten wie in der Zeile darüber: nach unten verlängern
			merged := false
			for i, o := range open {
				if o.x0 == r.x0 && o.x1 == r.x1 && o.y1 == ty {
					o.y1 = ty + 1
					next = append(next, o)
					open = append(open[:i], open[i+1:]...)
					merged = true
					break
				}
			}
			if !merged {
				next = append(next, r)
			}
		}
		done = append(done, open...)
		open = next
	}
	done = append(done, open...)
	if len(done) > 48 { // sehr verstreut: lieber wenige größere Bereiche (Zeilenbänder)
		done = done[:0]
		var band *run
		for ty := 0; ty < th; ty++ {
			lo, hi := -1, -1
			for tx := 0; tx < tw; tx++ {
				if mask[ty*tw+tx] {
					if lo < 0 {
						lo = tx
					}
					hi = tx + 1
				}
			}
			if lo < 0 {
				if band != nil {
					done = append(done, *band)
					band = nil
				}
				continue
			}
			if band == nil {
				band = &run{lo, hi, ty, ty + 1}
			} else {
				band.x0, band.x1, band.y1 = min(band.x0, lo), max(band.x1, hi), ty+1
			}
		}
		if band != nil {
			done = append(done, *band)
		}
	}
	out := make([]encRect, 0, len(done))
	for _, r := range done {
		x0, y0 := r.x0*tileSize, r.y0*tileSize
		x1, y1 := min(r.x1*tileSize, w), min(r.y1*tileSize, h)
		out = append(out, encRect{x0, y0, x1 - x0, y1 - y0})
	}
	return out
}

// splitRects teilt große Rechtecke in Streifen, damit mehrere Kerne gleichzeitig kodieren können.
func splitRects(rs []encRect, parts int) []encRect {
	const big = 300_000 // Pixel
	var out []encRect
	for _, r := range rs {
		if parts <= 1 || r.W*r.H < big {
			out = append(out, r)
			continue
		}
		n := min(parts, max(1, r.W*r.H/(big/2)))
		step := (r.H/n + tileSize - 1) / tileSize * tileSize
		for y := 0; y < r.H; y += step {
			out = append(out, encRect{r.X, r.Y + y, r.W, min(step, r.H-y)})
		}
	}
	return out
}

// encodeRects kodiert die Rechtecke parallel als JPEG.
func (e *screenEncoder) encodeRects(cur []byte, rs []encRect, q int) [][]byte {
	out := make([][]byte, len(rs))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for k := 0; k < min(e.workers, len(rs)); k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf bytes.Buffer
			for i := range jobs {
				buf.Reset()
				jpeg.Encode(&buf, e.crop(cur, rs[i]), &jpeg.Options{Quality: q})
				out[i] = append([]byte(nil), buf.Bytes()...)
			}
		}()
	}
	for i := range rs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return out
}

// crop schneidet ein Rechteck aus (BGRA → RGBA), bei scale 2 auf halbe Größe gemittelt.
func (e *screenEncoder) crop(cur []byte, r encRect) *image.RGBA {
	stride := e.w * 4
	if e.scale == 1 {
		img := image.NewRGBA(image.Rect(0, 0, r.W, r.H))
		for y := 0; y < r.H; y++ {
			s := cur[(r.Y+y)*stride+r.X*4:]
			d := img.Pix[y*img.Stride:]
			for x := 0; x < r.W*4; x += 4 {
				d[x], d[x+1], d[x+2], d[x+3] = s[x+2], s[x+1], s[x], 255
			}
		}
		return img
	}
	ow, oh := (r.W+1)/2, (r.H+1)/2
	img := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for y := 0; y < oh; y++ {
		sy0 := r.Y + 2*y
		sy1 := min(sy0+1, r.Y+r.H-1)
		a, b := cur[sy0*stride:], cur[sy1*stride:]
		d := img.Pix[y*img.Stride:]
		for x := 0; x < ow; x++ {
			sx0 := r.X + 2*x
			sx1 := min(sx0+1, r.X+r.W-1)
			p, q2, s, t := sx0*4, sx1*4, sx0*4, sx1*4
			d[x*4] = uint8((uint32(a[p+2]) + uint32(a[q2+2]) + uint32(b[s+2]) + uint32(b[t+2]) + 2) / 4)
			d[x*4+1] = uint8((uint32(a[p+1]) + uint32(a[q2+1]) + uint32(b[s+1]) + uint32(b[t+1]) + 2) / 4)
			d[x*4+2] = uint8((uint32(a[p]) + uint32(a[q2]) + uint32(b[s]) + uint32(b[t]) + 2) / 4)
			d[x*4+3] = 255
		}
	}
	return img
}

func (e *screenEncoder) packet(flags byte, rs []encRect, data [][]byte) []byte {
	ow, oh := e.outSize()
	size := 16
	for _, d := range data {
		size += 16 + len(d)
	}
	out := make([]byte, 16, size)
	copy(out, pktMagic)
	out[4] = flags
	le := binary.LittleEndian
	le.PutUint16(out[6:], uint16(ow))
	le.PutUint16(out[8:], uint16(oh))
	le.PutUint16(out[10:], uint16(len(rs)))
	e.seq++
	le.PutUint32(out[12:], e.seq)
	for i, r := range rs {
		var h [16]byte
		x, y := r.X/e.scale, r.Y/e.scale
		w, hh := (r.W+e.scale-1)/e.scale, (r.H+e.scale-1)/e.scale
		le.PutUint16(h[0:], uint16(x))
		le.PutUint16(h[2:], uint16(y))
		le.PutUint16(h[4:], uint16(w))
		le.PutUint16(h[6:], uint16(hh))
		h[8] = fmtJPEG
		le.PutUint32(h[12:], uint32(len(data[i])))
		out = append(out, h[:]...)
		out = append(out, data[i]...)
	}
	return out
}

// next liefert das nächste Paket oder nil, wenn es nichts zu senden gibt.
func (e *screenEncoder) next(cur []byte, p screenPreset, key bool, now time.Time) []byte {
	if key || !e.valid {
		rs := splitRects([]encRect{{0, 0, e.w, e.h}}, e.workers)
		data := e.encodeRects(cur, rs, p.sharpQ)
		copy(e.ref, cur)
		clear(e.soft)
		e.hasSoft, e.valid, e.lastChange = false, true, now
		return e.packet(pktKey, rs, data)
	}
	mask, n := e.diff(cur)
	if n > 0 {
		soft := float64(n)/float64(len(mask)) > softFrac
		q := p.sharpQ
		if soft {
			q = p.motionQ
		}
		rs := splitRects(mergeTiles(mask, e.tw, e.th, e.w, e.h), e.workers)
		data := e.encodeRects(cur, rs, q)
		for i, m := range mask {
			if m {
				e.soft[i] = soft
			}
		}
		e.hasSoft = e.hasSoft || soft
		copy(e.ref, cur)
		e.lastChange = now
		return e.packet(0, rs, data)
	}
	if e.hasSoft && now.Sub(e.lastChange) >= sharpWait { // Ruhe: unscharfe Stellen nachschärfen
		rs := splitRects(mergeTiles(e.soft, e.tw, e.th, e.w, e.h), e.workers)
		data := e.encodeRects(e.ref, rs, p.sharpQ)
		clear(e.soft)
		e.hasSoft = false
		return e.packet(pktSharp, rs, data)
	}
	return nil
}

// scaleFor: halbe Auflösung, wenn das Bild breiter ist als die Stufe erlaubt.
func scaleFor(w int, p screenPreset) int {
	if w > p.maxW {
		return 2
	}
	return 1
}

// pickArea wählt den Bereich zum gewünschten Monitor ("all" = alle zusammen).
func pickArea(mons []monitorInfo, virtual screenArea, want string) (screenArea, string) {
	if len(mons) == 0 {
		return virtual, "all"
	}
	if want == "all" {
		if len(mons) == 1 {
			m := mons[0]
			return screenArea{m.X, m.Y, m.W, m.H}, m.ID
		}
		return virtual, "all"
	}
	for _, m := range mons {
		if m.ID == want {
			return screenArea{m.X, m.Y, m.W, m.H}, m.ID
		}
	}
	for _, m := range mons {
		if m.Primary {
			return screenArea{m.X, m.Y, m.W, m.H}, m.ID
		}
	}
	m := mons[0]
	return screenArea{m.X, m.Y, m.W, m.H}, m.ID
}

func sameMonitors(a, b []monitorInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// monitorName: Herstellername des Bildschirms, nichtssagende Standardnamen weglassen.
func monitorName(s string) string {
	l := strings.ToLower(strings.TrimSpace(s))
	for _, g := range []string{"generic pnp", "generic non-pnp", "standardmonitor", "standard-monitor", "pnp-monitor", "default monitor"} {
		if strings.Contains(l, g) {
			return ""
		}
	}
	return strings.TrimSpace(s)
}

// sortMonitors: von links nach rechts (bei gleicher Position von oben nach unten).
func sortMonitors(m []monitorInfo) []monitorInfo {
	sort.SliceStable(m, func(i, j int) bool {
		if m[i].X != m[j].X {
			return m[i].X < m[j].X
		}
		return m[i].Y < m[j].Y
	})
	return m
}
