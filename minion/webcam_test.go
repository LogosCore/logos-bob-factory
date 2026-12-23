package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// fakeCam gives a small JPEG every 10 ms until closed (then io.EOF), or
// fails after fail pictures.
type fakeCam struct {
	mu     sync.Mutex
	closed bool
	frames int
	fail   int
	pic    []byte
}

func (c *fakeCam) Frame() ([]byte, error) {
	time.Sleep(10 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frames++
	if c.closed {
		return nil, io.EOF
	}
	if c.fail > 0 && c.frames > c.fail {
		return nil, errors.New("unplugged")
	}
	return c.pic, nil
}

func (c *fakeCam) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func (c *fakeCam) Name() string     { return "Fake camera" }
func (c *fakeCam) Size() (int, int) { return 320, 240 }

func withCam(t *testing.T, open func(string, int, int, int, int) (camSource, error)) {
	t.Helper()
	was := openCam
	openCam = open
	t.Cleanup(func() { openCam = was })
}

// grey is a w by h JPEG of one grey.
func grey(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 128
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A webcam task: its first part names one mjpeg track of the camera's
// size and the rate asked; its pictures wait until that part is
// delivered, then go as key frames, no more than the rate asked; a cancel
// ends it ok, the camera closed.
func TestWebcamOp(t *testing.T) {
	cam := &fakeCam{pic: grey(t, 320, 240)}
	var asked []any
	withCam(t, func(device string, w, h, fps, quality int) (camSource, error) {
		asked = []any{device, w, h, fps, quality}
		return cam, nil
	})
	r := newRunner(description{Ops: []uint64{opWebcam}}, &schedule{interval: time.Second})
	id := []byte("0123456789abcdef")
	r.start(protocol.TaskItem{T: protocol.ItemTask, Task: id, Cmd: opWebcam, Args: protocol.Args{webcamSize: "1280x720", webcamRate: "5", webcamDevice: "hp"}})
	time.Sleep(100 * time.Millisecond)

	items := r.outgoing()
	parts, media := mediaOf(items)
	if len(parts) != 1 || parts[0].Seq != 0 || len(media) != 0 {
		t.Fatalf("first message: parts %v, media %d", parts, len(media))
	}
	named, err := protocol.NamedResultData(protocol.ResultMediaStream, parts[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	s, err := protocol.ReadMediaStream(0, named)
	if err != nil {
		t.Fatal(err)
	}
	tr := s.Tracks[0]
	if s.Title != "Webcam" || len(s.Tracks) != 1 || tr.Kind != protocol.MediaVideo || tr.Codec != protocol.CodecMJPEG || tr.Width != 320 ||
		tr.Height != 240 || tr.FPS != 5 || tr.Label != "Fake camera" {
		t.Fatalf("stream %+v", s)
	}
	if asked[0] != "hp" || asked[1] != 1280 || asked[2] != 720 || asked[3] != 5 || asked[4] != 75 {
		t.Fatalf("opened with %v", asked)
	}
	r.delivered(items)
	time.Sleep(1100 * time.Millisecond)
	_, media = mediaOf(r.outgoing())
	// A picture each 10 ms, 5 a second kept: about 6 since it started.
	if len(media) < 4 || len(media) > 8 {
		t.Fatalf("%d pictures", len(media))
	}
	for i, f := range media {
		if f.Track != 1 || !f.Key || !bytes.Equal(f.Payload, cam.pic) || (i > 0 && f.TS-media[i-1].TS < 140) {
			t.Fatalf("picture %d: track %d, ts %d, key %v", i, f.Track, f.TS, f.Key)
		}
	}
	r.mu.Lock()
	r.tasks[0].cancel()
	r.mu.Unlock()
	if task := waitEnd(t, r, 3*time.Second); !task.ok || task.err != "" {
		t.Fatalf("cancelled: ok %v, %q", task.ok, task.err)
	}
	if !cam.closed {
		t.Fatal("the camera is open")
	}
}

// stuckCam is a camera whose read never returns once it gave one picture,
// closed or not: a driver that does not end it.
type stuckCam struct{ once atomic.Bool }

func (c *stuckCam) Frame() ([]byte, error) {
	if c.once.Swap(true) {
		select {}
	}
	return []byte{1}, nil
}
func (c *stuckCam) Close() error     { return nil }
func (c *stuckCam) Name() string     { return "Stuck camera" }
func (c *stuckCam) Size() (int, int) { return 320, 240 }

// A stopped task ends though its camera's read never does.
func TestWebcamStuckRead(t *testing.T) {
	was := camStopWait
	camStopWait = 50 * time.Millisecond
	t.Cleanup(func() { camStopWait = was })
	withCam(t, func(string, int, int, int, int) (camSource, error) { return &stuckCam{}, nil })
	r := newRunner(description{Ops: []uint64{opWebcam}}, &schedule{interval: time.Second})
	r.start(protocol.TaskItem{T: protocol.ItemTask, Task: []byte("0123456789abcdef"), Cmd: opWebcam})
	time.Sleep(50 * time.Millisecond)
	r.mu.Lock()
	r.tasks[0].cancel()
	r.mu.Unlock()
	if task := waitEnd(t, r, 2*time.Second); !task.ok || task.err != "" {
		t.Fatalf("stopped: ok %v, %q", task.ok, task.err)
	}
}

// A camera that cannot open, or stops, fails the task, saying why; so do
// params that do not fit.
func TestWebcamFails(t *testing.T) {
	withCam(t, func(string, int, int, int, int) (camSource, error) { return nil, errors.New("no camera") })
	if _, task := runOp(t, opWebcam, nil); task.ok || task.err != "no camera" {
		t.Fatalf("not opened: ok %v, %q", task.ok, task.err)
	}
	withCam(t, func(string, int, int, int, int) (camSource, error) { return &fakeCam{fail: 3, pic: []byte{1}}, nil })
	if _, task := runOp(t, opWebcam, nil); task.ok || task.err != "the camera stopped: unplugged" {
		t.Fatalf("stopped: ok %v, %q", task.ok, task.err)
	}
	withCam(t, func(string, int, int, int, int) (camSource, error) { return &fakeCam{pic: []byte{1}}, nil })
	if _, task := runOp(t, opWebcam, protocol.Args{webcamFor: uint64(150)}); !task.ok {
		t.Fatalf("for 150 ms: %q", task.err)
	}
	for _, args := range []protocol.Args{{webcamSize: "bad"}, {webcamSize: "8x8"}, {webcamSize: "99999x480"}, {webcamRate: "7"}, {webcamRate: "fast"}, {webcamQuality: uint64(5)}, {webcamQuality: uint64(99)}} {
		if _, task := runOp(t, opWebcam, args); task.ok || task.err == "" {
			t.Fatalf("%v: ok %v, %q", args, task.ok, task.err)
		}
	}
}

// Its params: 640x480 at 10 a second, quality 75, by default.
func TestWebcamArgs(t *testing.T) {
	w, h, fps, device, q, stop, err := webcamArgs(nil)
	if err != nil || w != 640 || h != 480 || fps != 10 || device != "" || q != 75 || stop != 0 {
		t.Fatalf("defaults: %d %d %d %q %d %s %v", w, h, fps, device, q, stop, err)
	}
	w, h, fps, _, q, stop, err = webcamArgs(protocol.Args{webcamSize: "960x540", webcamRate: uint64(30), webcamQuality: uint64(50), webcamFor: uint64(2000)})
	if err != nil || w != 960 || h != 540 || fps != 30 || q != 50 || stop != 2*time.Second {
		t.Fatalf("asked: %d %d %d %d %s %v", w, h, fps, q, stop, err)
	}
}

// Pacing: a camera's 30 a second kept to 10 (one in three), its 15 to 10
// (two in three), its 8 all kept; a pause, no burst after it.
func TestWebcamPace(t *testing.T) {
	kept := func(cameraFPS float64, seconds float64) int {
		p := webcamPace{period: 100}
		n := 0
		for i := 0.0; i < seconds*cameraFPS; i++ {
			if p.take(int64(i * 1000 / cameraFPS)) {
				n++
			}
		}
		return n
	}
	for _, c := range []struct {
		fps      float64
		min, max int
	}{{30, 99, 101}, {15, 99, 101}, {8, 80, 80}} {
		if n := kept(c.fps, 10); n < c.min || n > c.max {
			t.Errorf("a camera's %v a second for 10 s: %d kept", c.fps, n)
		}
	}
	p := webcamPace{period: 100}
	p.take(0)
	p.take(100)
	if !p.take(5000) || p.take(5033) || p.take(5066) || !p.take(5100) {
		t.Fatal("after a pause: a burst, or a picture lost")
	}
}

// A Motion-JPEG picture without its Huffman tables gets the standard ones
// (Go's encoder uses them too: the picture reads the same); one with its
// own, or not a JPEG, is as it was.
func TestWithHuffman(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for y := range 48 {
		for x := range 64 {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 5), 100, 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	full := b.Bytes()
	if !bytes.Equal(withHuffman(full), full) {
		t.Fatal("a picture with its tables changed")
	}
	// Its DHT segments cut out, as a webcam sends it.
	var bare []byte
	for at := 2; ; {
		if full[at+1] == 0xDA {
			bare = append(append([]byte{0xFF, 0xD8}, bare...), full[at:]...)
			break
		}
		n := 2 + (int(full[at+2])<<8 | int(full[at+3]))
		if full[at+1] != 0xC4 {
			bare = append(bare, full[at:at+n]...)
		}
		at += n
	}
	if bytes.Contains(bare[:bytes.Index(bare, []byte{0xFF, 0xDA})], []byte{0xFF, 0xC4}) {
		t.Fatal("its tables are still in it")
	}
	if _, err := jpeg.Decode(bytes.NewReader(bare)); err == nil {
		t.Fatal("a picture without tables reads: the test proves nothing")
	}
	fixed := withHuffman(bare)
	a, err := jpeg.Decode(bytes.NewReader(fixed))
	if err != nil {
		t.Fatal(err)
	}
	want, _ := jpeg.Decode(bytes.NewReader(full))
	for _, p := range []image.Point{{0, 0}, {33, 21}, {63, 47}} {
		if a.At(p.X, p.Y) != want.At(p.X, p.Y) {
			t.Fatalf("at %v: %v, want %v", p, a.At(p.X, p.Y), want.At(p.X, p.Y))
		}
	}
	if string(withHuffman([]byte("not a jpeg"))) != "not a jpeg" {
		t.Fatal("not a JPEG changed")
	}
}

// YUYV to JPEG: its size, and its colour (a mid grey).
func TestYUYVJPEG(t *testing.T) {
	w, h := 16, 8
	b := make([]byte, w*h*2)
	for i := 0; i < len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = 128, 128, 128, 128
	}
	out, err := yuyvJPEG(b, w, h, 80)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil || img.Bounds().Dx() != w || img.Bounds().Dy() != h {
		t.Fatalf("%v %v", img.Bounds(), err)
	}
	r, g, bl, _ := img.At(5, 5).RGBA()
	if r>>8 < 120 || r>>8 > 136 || g>>8 < 120 || g>>8 > 136 || bl>>8 < 120 || bl>>8 > 136 {
		t.Fatalf("colour %d %d %d", r>>8, g>>8, bl>>8)
	}
	if _, err := yuyvJPEG(b[:10], w, h, 80); err == nil {
		t.Fatal("a short picture made a JPEG")
	}
}
