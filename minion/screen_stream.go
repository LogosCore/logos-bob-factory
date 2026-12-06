package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"log"
	"slices"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// screenStream streams the host's screen (docs:
// contracts/task-results-and-actions, media_stream): one video track of
// JPEG pictures (mjpeg, made here: plain Go, no encoder) of every screen
// or one of them, as screenshot takes them (GDI on Windows, an X
// display elsewhere), at the rate asked, made smaller as asked, until the
// task is stopped or its time is up (either ends it ok). A screen that
// does not change sends a picture each screenStill only: what its viewers
// see stays, and one who comes later gets it.

// screenRates are the rates a screen stream may ask for, a second.
var screenRates = []int{1, 2, 5, 10, 15}

// screenScales are the sizes it may send its pictures at, percent of the
// screen's.
var screenScales = []int{100, 75, 50, 25}

// screenStill is how often a picture of a screen that has not changed goes
// (tests shorten it).
var screenStill = 2 * time.Second

// screenSource is a screen open to take pictures of, again and again.
type screenSource interface {
	// Grab takes a picture of it now.
	Grab() (*image.RGBA, error)
	io.Closer
	// Name is which screen it is (a monitor's name, an X display); Size
	// its pictures'.
	Name() string
	Size() (int, int)
}

// openScreen opens screen n (0: every screen) of X display xDisplay where
// there is one (screen_stream_*.go).
var openScreen = openHostScreen

// screenArgs reads a screen stream's params: the screen (0), the rate (5),
// the scale (100), the quality (70), the X display, and for how long.
func screenArgs(args protocol.Args) (n, fps, scale, quality int, xDisplay string, stopAfter time.Duration, err error) {
	if v, ok := protocol.ArgInt(args, screenStreamScreen); ok {
		n = int(v)
	}
	if n < 0 {
		return 0, 0, 0, 0, "", 0, errors.New("screen is 0 for every screen, or a screen's number from 1")
	}
	fps = 5
	if v, ok, err := micNumber(args, screenStreamRate, "rate"); err != nil {
		return 0, 0, 0, 0, "", 0, err
	} else if ok {
		fps = v
	}
	if !slices.Contains(screenRates, fps) {
		return 0, 0, 0, 0, "", 0, errors.New("rate is 1, 2, 5, 10 or 15 pictures a second")
	}
	scale = 100
	if v, ok, err := micNumber(args, screenStreamScale, "scale"); err != nil {
		return 0, 0, 0, 0, "", 0, err
	} else if ok {
		scale = v
	}
	if !slices.Contains(screenScales, scale) {
		return 0, 0, 0, 0, "", 0, errors.New("scale is 100, 75, 50 or 25 percent")
	}
	quality = 70
	if v, ok := protocol.ArgInt(args, screenStreamQuality); ok {
		quality = int(v)
	}
	if quality < 10 || quality > 95 {
		return 0, 0, 0, 0, "", 0, errors.New("quality is 10 to 95")
	}
	xDisplay, _ = protocol.ArgString(args, screenStreamXDisplay)
	stopAfter, _ = protocol.ArgDuration(args, screenStreamFor)
	return n, fps, scale, quality, xDisplay, stopAfter, nil
}

// scaledSize is w by h at scale percent, even and 2 at least (JPEG's 4:2:0
// and H.264's want even sizes).
func scaledSize(w, h, scale int) (int, int) {
	return max(2, w*scale/100&^1), max(2, h*scale/100&^1)
}

// screenStream runs a screen stream.
func (r *runner) screenStream(ctx context.Context, t *task, args protocol.Args) {
	n, fps, scale, quality, xDisplay, stopAfter, err := screenArgs(args)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	src, err := openScreen(n, xDisplay)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	sw, sh := src.Size()
	w, h := scaledSize(sw, sh, scale)
	label := src.Name()
	if label == "" {
		label = "Screen"
	}
	r.write(t, nil, protocol.MediaStream{Title: "Screen", Tracks: []protocol.MediaTrack{{
		ID: 1, Kind: protocol.MediaVideo, Codec: protocol.CodecMJPEG, Label: micLabel(label),
		Width: uint64(w), Height: uint64(h), FPS: uint64(fps),
	}}})

	stop := make(chan struct{})
	read := make(chan error, 1)
	go func() {
		start := time.Now()
		tick := time.NewTicker(time.Second / time.Duration(fps))
		defer tick.Stop()
		var last []byte
		var sent time.Time
		for {
			img, err := src.Grab()
			if err != nil {
				read <- err
				return
			}
			// The same as the last one sent, and not long since: none.
			if bytes.Equal(img.Pix, last) && time.Since(sent) < screenStill {
				img = nil
			}
			if img != nil {
				last = append(last[:0], img.Pix...)
				sent = time.Now()
				pic, err := screenJPEG(img, w, h, quality)
				if err != nil {
					read <- err
					return
				}
				r.media.put(t.id, 1, uint64(time.Since(start).Milliseconds()), true, pic)
			}
			select {
			case <-stop:
				read <- io.EOF
				return
			case <-tick.C:
			}
		}
	}()

	var deadline <-chan time.Time
	if stopAfter > 0 {
		timer := time.NewTimer(stopAfter)
		defer timer.Stop()
		deadline = timer.C
	}
	// Stopped, or its time is up: either is how a stream ends, ok; a screen
	// that cannot be taken any more (the X display gone, the desktop
	// locked) ends it failed.
	var why string
	ok := true
	select {
	case <-ctx.Done():
	case <-deadline:
	case err := <-read:
		ok = false
		why = "the screen could not be taken: " + err.Error()
		read <- err
	}
	close(stop)
	<-read
	if err := src.Close(); err != nil {
		log.Printf("task %x: screen stream: close: %v", t.id[:4], err)
	}
	r.end(t, ok, nil, why)
}

// screenJPEG is a picture, made w by h (an area's average each pixel),
// as a JPEG at quality.
func screenJPEG(img *image.RGBA, w, h, quality int) ([]byte, error) {
	if img.Bounds().Dx() != w || img.Bounds().Dy() != h {
		img = shrink(img, w, h)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// shrink is src made w by h (no bigger than it), each pixel the average of
// those of src it covers.
func shrink(src *image.RGBA, w, h int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0, y1 := y*sh/h, max((y+1)*sh/h, y*sh/h+1)
		for x := range w {
			x0, x1 := x*sw/w, max((x+1)*sw/w, x*sw/w+1)
			var r, g, b, n uint32
			for sy := y0; sy < y1; sy++ {
				row := src.Pix[(sy)*src.Stride:]
				for sx := x0; sx < x1; sx++ {
					p := row[sx*4:]
					r += uint32(p[0])
					g += uint32(p[1])
					b += uint32(p[2])
					n++
				}
			}
			d := dst.Pix[y*dst.Stride+x*4:]
			d[0], d[1], d[2], d[3] = uint8(r/n), uint8(g/n), uint8(b/n), 255
		}
	}
	return dst
}
