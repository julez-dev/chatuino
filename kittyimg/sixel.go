package kittyimg

import (
	"bytes"
	"fmt"
	"image"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/sixel"
	"github.com/charmbracelet/x/term"
)

// SixelOutput expands single-column markers only after Bubble Tea has wrapped,
// clipped and diffed the frame. A partial redraw can start at any image column.
type SixelOutput struct {
	term.File
	mu     sync.RWMutex
	next   rune
	images map[string]sixelImage
	tiles  map[rune]string
}

type sixelImage struct {
	text     string
	lastUsed time.Time
}

func NewSixelOutput(f term.File) *SixelOutput {
	return &SixelOutput{File: f, next: 0xF0000, images: make(map[string]sixelImage), tiles: make(map[rune]string)}
}

func (s *SixelOutput) Write(p []byte) (int, error) {
	// Plane 15 private-use markers start with the UTF-8 byte 0xf3.
	if bytes.IndexByte(p, 0xf3) < 0 {
		return s.File.Write(p)
	}
	var out bytes.Buffer
	s.mu.RLock()
	for rest := p; len(rest) > 0; {
		seq, _, n, _ := ansi.DecodeSequence(rest, 0, nil)
		r, size := utf8.DecodeRune(seq)
		if tile, ok := s.tiles[r]; ok && size == n {
			out.WriteString(tile)
		} else if r >= 0xf0000 && r < s.next && size == n {
			out.WriteByte(' ') // expired image
		} else {
			out.Write(seq)
		}
		rest = rest[n:]
	}
	s.mu.RUnlock()
	if _, err := out.WriteTo(s.File); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *SixelOutput) cleanup(age time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, im := range s.images {
		if age > 0 && time.Since(im.lastUsed) <= age {
			continue
		}
		for _, r := range im.text {
			delete(s.tiles, r)
		}
		delete(s.images, id)
	}
}

func (s *SixelOutput) convert(d *DisplayManager, u DisplayUnit) (KittyDisplayUnit, error) {
	s.mu.Lock()
	im, ok := s.images[u.ID]
	if ok {
		im.lastUsed = time.Now()
		s.images[u.ID] = im
	}
	s.mu.Unlock()
	if ok {
		return KittyDisplayUnit{ReplacementText: im.text}, nil
	}

	body, _, err := u.Load()
	if err != nil {
		return KittyDisplayUnit{}, err
	}
	defer body.Close()
	img, _, err := image.Decode(body)
	if err != nil {
		return KittyDisplayUnit{}, err
	}
	if u.RightPadding > 0 {
		img = addRightPadding(img, u.RightPadding)
	}
	b := img.Bounds()
	cell := d.cellSize()
	w, h := int(cell.Width), int(cell.Height)
	cols := d.colsFor(b.Dx(), b.Dy())
	if w < 1 || h < 1 || w > 256 || h > 256 || cols > 64 || b.Empty() {
		return KittyDisplayUnit{}, fmt.Errorf("invalid sixel geometry")
	}
	tiles := make([]string, cols)
	for col := range cols {
		tile := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := range h {
			for x := range w {
				srcX := (col*w + x) * b.Dy() / h
				if srcX < b.Dx() {
					tile.Set(x, y, img.At(b.Min.X+srcX, b.Min.Y+y*b.Dy()/h))
				}
			}
		}
		var payload bytes.Buffer
		if err := new(sixel.Encoder).Encode(&payload, tile); err != nil {
			return KittyDisplayUnit{}, err
		}
		// Clear stale pixels and advance exactly one cell regardless of where
		// the terminal leaves the cursor after a Sixel sequence.
		tiles[col] = "\x1b[X\x1b7" + ansi.SixelGraphics(0, 1, 0, payload.Bytes()) + "\x1b8\x1b[C"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.images[u.ID]; ok {
		return KittyDisplayUnit{ReplacementText: existing.text}, nil
	}
	// Never reuse a marker: old scrollback must not show another user's badge.
	if s.next+rune(cols) > 0xFFFFE {
		return KittyDisplayUnit{}, fmt.Errorf("sixel marker space exhausted")
	}
	markers := make([]rune, cols)
	for i, tile := range tiles {
		markers[i] = s.next
		s.tiles[s.next] = tile
		s.next++
	}
	im = sixelImage{text: string(markers), lastUsed: time.Now()}
	s.images[u.ID] = im
	return KittyDisplayUnit{ReplacementText: im.text}, nil
}
