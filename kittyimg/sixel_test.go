package kittyimg

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/sixel"
	"github.com/stretchr/testify/require"
)

type sixelTerminal struct{ bytes.Buffer }

func (*sixelTerminal) Close() error { return nil }
func (*sixelTerminal) Fd() uintptr  { return 1 }

func TestSixelLayout(t *testing.T) {
	term := new(sixelTerminal)
	output := NewSixelOutput(term)
	dm := NewDisplayManager(nil, CellSize{Width: 6, Height: 12}, DisplayOptions{Sixel: output})
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := range 2 {
		img.Set(0, y, color.RGBA{255, 0, 0, 255})
		img.Set(1, y, color.RGBA{0, 0, 255, 255})
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	u := DisplayUnit{ID: "split", Load: func() (io.ReadCloser, string, error) { return io.NopCloser(&buf), "image/png", nil }}
	got, err := dm.Convert(u)
	require.NoError(t, err)
	require.Empty(t, got.PrepareCommand)
	same, err := dm.Convert(u)
	require.NoError(t, err)
	require.Equal(t, got, same)
	text := got.ReplacementText
	require.Equal(t, 5, ansi.StringWidth("界"+text+"!"))
	require.Equal(t, "a"+text+"\nb", ansi.Hardwrap("a"+text+"b", 3, true))
	for col, r := range text {
		term.Reset()
		p := []byte("x" + string(r) + "y")
		n, err := output.Write(p)
		require.NoError(t, err)
		require.Equal(t, len(p), n)
		frame := term.String()
		require.True(t, strings.HasPrefix(frame, "x\x1b[X\x1b7\x1bP0;1q"))
		require.True(t, strings.HasSuffix(frame, "\x1b\\\x1b8\x1b[Cy"))
		_, rest, _ := strings.Cut(frame, "q")
		payload, _, _ := strings.Cut(rest, "\x1b")
		tile, err := new(sixel.Decoder).Decode(strings.NewReader(payload))
		require.NoError(t, err)
		require.Equal(t, image.Rect(0, 0, 6, 12), tile.Bounds())
		red, _, blue, _ := tile.At(2, 3).RGBA()
		require.Equal(t, col == 0, red > blue)
	}
	term.Reset()
	_, err = output.Write([]byte("\x1b]0;" + text + "\x07" + text + text))
	require.NoError(t, err)
	require.Equal(t, 4, strings.Count(term.String(), "\x1bP"))
	require.Empty(t, dm.CleanupOldImagesCommand(time.Hour))
	require.Len(t, output.tiles, 2)
	require.Empty(t, dm.CleanupAllImagesCommand())
	require.Empty(t, output.tiles)
	_, err = dm.Convert(u)
	require.Error(t, err)
}
