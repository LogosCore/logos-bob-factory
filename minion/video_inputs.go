package main

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// videoInputs lists the cameras the webcam command may stream, in the
// host's order (webcam_*.go): each one's name (what its Camera param
// takes, or a part of it), its device path where the host has one, the
// formats it gives, its pictures' sizes, its fastest rate, its bus, and
// the one taken when Camera is left out. Linux: Video4Linux's capture
// devices; Windows: Media Foundation's (their formats read, the camera
// not started).
func (r *runner) videoInputs(t *task) {
	ins, err := hostVideoInputs()
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	r.sendTable(t, "Cameras", videoInputColumns, videoInputRows(ins))
}

// videoInput is one of the host's cameras: an empty field is one the host
// does not say.
type videoInput struct {
	name, path, bus string
	formats         []string
	// sizes are its pictures' sizes, width by height; stepwise a camera
	// that gives any size within these (min, max).
	sizes    [][2]int
	stepwise bool
	// fps is the fastest it gives, a second (0: it does not say).
	fps       float64
	isDefault bool
}

var videoInputColumns = []protocol.TableColumn{
	textCol("camera", "Camera"), textCol("path", "Path"), textCol("formats", "Formats"), textCol("sizes", "Sizes"),
	{Key: "fps", Label: "Up to", Type: protocol.FieldInt, Unit: "fps"},
	textCol("bus", "Bus"),
	{Key: "default", Label: "Default", Type: protocol.FieldBool},
}

// videoInputRows are the cameras as rows, in the host's order: sizes the
// largest first, formats as the camera lists them.
func videoInputRows(ins []videoInput) [][]any {
	rows := make([][]any, 0, len(ins))
	for _, in := range ins {
		sizes := slices.Clone(in.sizes)
		slices.SortFunc(sizes, func(a, b [2]int) int {
			return cmp.Or(cmp.Compare(b[0]*b[1], a[0]*a[1]), cmp.Compare(b[0], a[0]), cmp.Compare(b[1], a[1]))
		})
		sizes = slices.Compact(sizes)
		texts := make([]string, len(sizes))
		for i, s := range sizes {
			texts[i] = fmt.Sprintf("%dx%d", s[0], s[1])
		}
		sizeText := strings.Join(texts, ", ")
		if in.stepwise && len(texts) == 2 {
			sizeText = texts[1] + " to " + texts[0]
		}
		rows = append(rows, []any{in.name, orNil(in.path), orNil(strings.Join(uniqueStrings(in.formats), ", ")), orNil(sizeText),
			orNil(int64(math.Round(in.fps))), orNil(in.bus), in.isDefault})
	}
	return rows
}

// uniqueStrings is ss without repeats, in order.
func uniqueStrings(ss []string) []string {
	var out []string
	for _, s := range ss {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
