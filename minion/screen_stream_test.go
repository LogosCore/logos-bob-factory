package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"sync"
	"testing"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// fakeScreen is a 200 by 100 screen: still (each picture the same), or
// changing (each one another grey); it fails after fail pictures.
type fakeScreen struct {
	mu       sync.Mutex
	changing bool
	grabs    int
	fail     int
	closed   bool
}

func (s *fakeScreen) Grab() (*image.RGBA, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.grabs++
	if s.fail > 0 && s.grabs > s.fail {
		return nil, errors.New("the display went away")
	}
	img := image.NewRGBA(image.Rect(0, 0, 200, 100))
	grey := uint8(100)
	if s.changing {
		grey = uint8(s.grabs)
	}
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = grey, grey, grey, 255
	}
	return img, nil
}

func (s *fakeScreen) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *fakeScreen) Name() string     { return "DP-1" }
func (s *fakeScreen) Size() (int, int) { return 200, 100 }

func withScreen(t *testing.T, s *fakeScreen, err error) *[]any {
	t.Helper()
	asked := new([]any)
	was := openScreen
	openScreen = func(n int, d string) (screenSource, error) {
		*asked = []any{n, d}
		if err != nil {
			return nil, err
		}
		return s, nil
	}
	t.Cleanup(func() { openScreen = was })
	return asked
}

// A screen stream: its first part names one mjpeg track at the scale's
// size and the rate; a changing screen goes at the rate, as JPEGs of that
// size; a still one, a picture each screenStill; a cancel ends it ok, the
// screen let go.
func TestScreenStreamOp(t *testing.T) {
	was := screenStill
	screenStill = 300 * time.Millisecond
	t.Cleanup(func() { screenStill = was })
	for _, changing := range []bool{true, false} {
		scr := &fakeScreen{changing: changing}
		asked := withScreen(t, scr, nil)
		r := newRunner(description{Ops: []uint64{opScreenStream}}, &schedule{interval: time.Second})
		id := []byte("0123456789abcdef")
		r.start(protocol.TaskItem{T: protocol.ItemTask, Task: id, Cmd: opScreenStream,
			Args: protocol.Args{screenStreamScreen: uint64(1), screenStreamRate: "10", screenStreamScale: "50", screenStreamXDisplay: ":1"}})
		time.Sleep(50 * time.Millisecond)
		items := r.outgoing()
		parts, _ := mediaOf(items)
		if len(parts) != 1 {
			t.Fatalf("first message: %v", parts)
		}
		named, _ := protocol.NamedResultData(protocol.ResultMediaStream, parts[0].Data)
		s, err := protocol.ReadMediaStream(0, named)
		if err != nil {
			t.Fatal(err)
		}
		tr := s.Tracks[0]
		if s.Title != "Screen" || tr.Codec != protocol.CodecMJPEG || tr.Width != 100 || tr.Height != 50 || tr.FPS != 10 || tr.Label != "DP-1" {
			t.Fatalf("stream %+v", s)
		}
		if (*asked)[0] != 1 || (*asked)[1] != ":1" {
			t.Fatalf("opened %v", *asked)
		}
		r.delivered(items)
		time.Sleep(time.Second)
		_, media := mediaOf(r.outgoing())
		lo, hi := 8, 12
		if !changing {
			// Its first, then one each 300 ms.
			lo, hi = 3, 5
		}
		if len(media) < lo || len(media) > hi {
			t.Fatalf("changing %v: %d pictures in a second", changing, len(media))
		}
		img, err := jpeg.Decode(bytes.NewReader(media[0].Payload))
		if err != nil || img.Bounds().Dx() != 100 || img.Bounds().Dy() != 50 {
			t.Fatalf("a picture: %v %v", img.Bounds(), err)
		}
		r.mu.Lock()
		r.tasks[0].cancel()
		r.mu.Unlock()
		if task := waitEnd(t, r, 3*time.Second); !task.ok {
			t.Fatalf("cancelled: %q", task.err)
		}
		if !scr.closed {
			t.Fatal("the screen is held")
		}
	}
}

// A screen that cannot be opened, or taken any more, fails the task; so
// do params that do not fit.
func TestScreenStreamFails(t *testing.T) {
	withScreen(t, nil, errors.New("no X display"))
	if _, task := runOp(t, opScreenStream, nil); task.ok || task.err != "no X display" {
		t.Fatalf("not opened: %v %q", task.ok, task.err)
	}
	withScreen(t, &fakeScreen{changing: true, fail: 2}, nil)
	if _, task := runOp(t, opScreenStream, nil); task.ok || task.err != "the screen could not be taken: the display went away" {
		t.Fatalf("lost: %v %q", task.ok, task.err)
	}
	for _, args := range []protocol.Args{{screenStreamRate: "30"}, {screenStreamScale: "60"}, {screenStreamQuality: uint64(5)}, {screenStreamScreen: int64(-1)}} {
		if _, task := runOp(t, opScreenStream, args); task.ok || task.err == "" {
			t.Fatalf("%v: %v %q", args, task.ok, task.err)
		}
	}
}

// Its params' defaults: every screen, 5 a second, full size, quality 70.
func TestScreenArgs(t *testing.T) {
	n, fps, scale, q, d, stop, err := screenArgs(nil)
	if err != nil || n != 0 || fps != 5 || scale != 100 || q != 70 || d != "" || stop != 0 {
		t.Fatalf("%d %d %d %d %q %s %v", n, fps, scale, q, d, stop, err)
	}
}

// Made smaller: even sizes; each pixel its area's average.
func TestShrink(t *testing.T) {
	if w, h := scaledSize(1366, 769, 75); w != 1024 || h != 576 {
		t.Fatalf("75%% of 1366x769: %dx%d", w, h)
	}
	if w, h := scaledSize(3, 3, 25); w != 2 || h != 2 {
		t.Fatalf("25%% of 3x3: %dx%d", w, h)
	}
	src := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for x := range 4 {
		for y := range 2 {
			v := uint8(0)
			if x%2 == 1 {
				v = 200
			}
			src.Set(x, y, color.RGBA{v, v / 2, 0, 255})
		}
	}
	d := shrink(src, 2, 1)
	if got := d.RGBAAt(0, 0); got != (color.RGBA{100, 50, 0, 255}) || d.RGBAAt(1, 0) != got {
		t.Fatalf("shrunk: %v %v", d.RGBAAt(0, 0), d.RGBAAt(1, 0))
	}
}
