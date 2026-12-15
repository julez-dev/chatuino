package emote

import (
	"testing"

	"github.com/julez-dev/chatuino/twitch/seventv"
	"github.com/stretchr/testify/require"
)

func TestPickSevenTVFile(t *testing.T) {
	t.Parallel()

	files := func(sizes map[string]int) []seventv.Files {
		var out []seventv.Files
		for _, name := range []string{"1x.avif", "1x.webp", "1x.gif", "1x.png", "2x.webp"} {
			if size, ok := sizes[name]; ok {
				out = append(out, seventv.Files{Name: name, Size: size})
			}
		}
		return out
	}

	tests := []struct {
		name     string
		animated bool
		files    []seventv.Files
		want     string
	}{
		// real sizes of 7TV emote "jah" (01JE0XYD93NPSAXC6EQDYJ69J0)
		{"animated avif smallest", true, files(map[string]int{"1x.gif": 553261, "1x.webp": 113298, "1x.avif": 85608}), "1x.avif"},
		// real sizes of 7TV emote "YAP"
		{"animated gif smallest", true, files(map[string]int{"1x.gif": 2696, "1x.webp": 15630, "1x.avif": 4273}), "1x.gif"},
		{"animated webp smallest", true, files(map[string]int{"1x.gif": 900, "1x.webp": 100, "1x.avif": 300}), "1x.webp"},
		{"animated no sizes keeps gif", true, files(map[string]int{"1x.gif": 0, "1x.webp": 0, "1x.avif": 0}), "1x.gif"},
		{"animated no sizes no gif", true, files(map[string]int{"1x.webp": 0, "1x.avif": 0}), "1x.avif"},
		{"animated only webp", true, files(map[string]int{"1x.webp": 10}), "1x.webp"},
		{"static prefers png", false, files(map[string]int{"1x.png": 900, "1x.webp": 100, "1x.avif": 50}), "1x.png"},
		{"static falls back to avif", false, files(map[string]int{"1x.webp": 100, "1x.avif": 50}), "1x.avif"},
		{"nothing at 1x", true, files(map[string]int{"2x.webp": 10}), ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, pickSevenTVFile(tt.animated, tt.files))
		})
	}
}
