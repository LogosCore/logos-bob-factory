package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// webcam streams what the host's camera sees (docs:
// contracts/task-results-and-actions, media_stream): one video track of
// JPEG pictures (mjpeg: the camera's own where it gives them, else made
// here from its raw ones, plain Go: no encoder), at the rate asked, until
// the task is stopped or its time is up (either ends it ok). Linux: Video4Linux
// (webcam_linux.go); Windows: Media Foundation (webcam_windows.go). Its
// pictures go as media items (media.go), every one a key frame: the oldest
// dropped when the link does not carry them.

// webcamMinDim and webcamMaxDim bound the picture dimensions a webcam task may
// ask for (WxH); the camera's nearest supported mode is taken.
const (
	webcamMinDim = 16
	webcamMaxDim = 7680
)

// webcamRates are the frame rates a task may ask for, a second: the camera
// gives its own, the pictures past the rate asked are dropped.
var webcamRates = []int{1, 2, 5, 10, 15, 30}

// camSource is an open camera.
type camSource interface {
	// Frame waits for its next picture: a JPEG, whole (its Huffman tables
	// in it). It returns once the camera is closed.
	Frame() ([]byte, error)
	io.Closer
	// Name is the camera's, as the host says it; Size its pictures'.
	Name() string
	Size() (int, int)
}

// camStopWait is how long a stopped webcam task waits for its camera's
// last read: one that never returns (a driver that does not end it) leaves
// it behind, and the task ends all the same.
var camStopWait = 5 * time.Second

// openCam opens the host's camera (webcam_*.go): device, a part of a
// camera's name (or, on Linux, its /dev path; none: the first), its
// pictures' size and rate as near as it gives, quality JPEG's for those
// made here.
var openCam = openHostCam

// webcamArgs reads a webcam task's params: the size (640x480 by default),
// the rate (10), the device, the quality (75) and for how long.
func webcamArgs(args protocol.Args) (w, h, fps int, device string, quality int, stopAfter time.Duration, err error) {
	size := "640x480"
	if s, ok := protocol.ArgString(args, webcamSize); ok && s != "" {
		size = s
	}
	ws, hs, ok := strings.Cut(strings.ToLower(strings.TrimSpace(size)), "x")
	w, wErr := strconv.Atoi(ws)
	h, hErr := strconv.Atoi(hs)
	if !ok || wErr != nil || hErr != nil || w < webcamMinDim || w > webcamMaxDim || h < webcamMinDim || h > webcamMaxDim {
		return 0, 0, 0, "", 0, 0, fmt.Errorf("size must be WxH (%d..%d), e.g. 640x480", webcamMinDim, webcamMaxDim)
	}
	fps = 10
	if n, ok, err := micNumber(args, webcamRate, "rate"); err != nil {
		return 0, 0, 0, "", 0, 0, err
	} else if ok {
		fps = n
	}
	if !slices.Contains(webcamRates, fps) {
		return 0, 0, 0, "", 0, 0, errors.New("rate is 1, 2, 5, 10, 15 or 30 pictures a second")
	}
	quality = 75
	if n, ok := protocol.ArgInt(args, webcamQuality); ok {
		quality = int(n)
	}
	if quality < 10 || quality > 95 {
		return 0, 0, 0, "", 0, 0, errors.New("quality is 10 to 95")
	}
	device, _ = protocol.ArgString(args, webcamDevice)
	stopAfter, _ = protocol.ArgDuration(args, webcamFor)
	return w, h, fps, device, quality, stopAfter, nil
}

// webcamPace drops pictures past fps: true when one taken at ms (from the
// stream's start) goes, next the earliest the next one does.
type webcamPace struct {
	period float64
	next   float64
}

func (p *webcamPace) take(ms int64) bool {
	t := float64(ms)
	// A little early is on time: a camera's 30 a second are not exactly 33 ms apart.
	if t < p.next-p.period*0.25 {
		return false
	}
	// The next slot: one period on (the rate kept on average); after a
	// pause (later than a period), a period from now (no burst to catch up).
	if t > p.next+p.period {
		p.next = t + p.period
	} else {
		p.next += p.period
	}
	return true
}

// webcam runs a webcam stream.
func (r *runner) webcam(ctx context.Context, t *task, args protocol.Args) {
	w, h, fps, device, quality, stopAfter, err := webcamArgs(args)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	src, err := openCam(device, w, h, fps, quality)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	cw, ch := src.Size()
	r.write(t, nil, protocol.MediaStream{Title: "Webcam", Tracks: []protocol.MediaTrack{{
		ID: 1, Kind: protocol.MediaVideo, Codec: protocol.CodecMJPEG, Label: micLabel(src.Name()),
		Width: uint64(cw), Height: uint64(ch), FPS: uint64(fps),
	}}})

	read := make(chan error, 1)
	go func() {
		start := time.Now()
		pace := webcamPace{period: 1000 / float64(fps)}
		for {
			f, err := src.Frame()
			if err != nil {
				read <- err
				return
			}
			ms := time.Since(start).Milliseconds()
			if pace.take(ms) {
				r.media.put(t.id, 1, uint64(ms), true, f)
			}
		}
	}()

	var deadline <-chan time.Time
	if stopAfter > 0 {
		timer := time.NewTimer(stopAfter)
		defer timer.Stop()
		deadline = timer.C
	}
	// Stopped, or its time is up: either is how a stream ends, ok; a camera
	// that fails (unplugged, taken) ends it failed.
	var why string
	ok := true
	select {
	case <-ctx.Done():
	case <-deadline:
	case err := <-read:
		ok = false
		why = "the camera stopped: " + err.Error()
		if errors.Is(err, io.EOF) {
			why = "the camera stopped"
		}
		read <- err
	}
	if err := src.Close(); err != nil {
		log.Printf("task %x: webcam: close: %v", t.id[:4], err)
	}
	select {
	case <-read:
	case <-time.After(camStopWait):
		log.Printf("task %x: webcam: the camera's read did not end in %s: left behind", t.id[:4], camStopWait)
	}
	r.end(t, ok, nil, why)
}

// yuyvJPEG is a YUYV 4:2:2 picture (Y0 U Y1 V, w by h) as a JPEG at quality.
func yuyvJPEG(b []byte, w, h, quality int) ([]byte, error) {
	if w < 2 || h < 1 || len(b) < w*h*2 {
		return nil, fmt.Errorf("a %dx%d YUYV picture of %d bytes", w, h, len(b))
	}
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio422)
	for y := range h {
		row := b[y*w*2:]
		for x := 0; x+1 < w; x += 2 {
			i := x * 2
			img.Y[y*img.YStride+x] = row[i]
			img.Y[y*img.YStride+x+1] = row[i+2]
			img.Cb[y*img.CStride+x/2] = row[i+1]
			img.Cr[y*img.CStride+x/2] = row[i+3]
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// withHuffman is a camera's JPEG with its Huffman tables: many webcams'
// Motion-JPEG pictures leave them out, the standard ones (JPEG's Annex
// K.3, as Motion-JPEG means) taken for granted, which not every decoder
// does. A picture with its own, or that does not read as a JPEG, is
// returned as it is.
func withHuffman(b []byte) []byte {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return b
	}
	at := 2
	for at+4 <= len(b) {
		if b[at] != 0xFF {
			return b
		}
		marker := b[at+1]
		switch {
		case marker == 0xC4:
			return b
		case marker == 0xDA:
			out := make([]byte, 0, len(b)+len(stdDHT))
			out = append(out, b[:at]...)
			out = append(out, stdDHT...)
			return append(out, b[at:]...)
		case marker == 0xD8 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 || marker == 0xFF:
			at += 2
			if marker == 0xFF {
				at--
			}
			continue
		}
		at += 2 + (int(b[at+2])<<8 | int(b[at+3]))
	}
	return b
}

// stdDHT is a DHT segment of JPEG's standard tables (Annex K.3): luminance
// DC (class 0, id 0), luminance AC (1, 0), chrominance DC (0, 1) and AC
// (1, 1).
var stdDHT = func() []byte {
	tables := []struct {
		class, id byte
		bits      [16]byte
		vals      []byte
	}{
		{0, 0, [16]byte{0, 1, 5, 1, 1, 1, 1, 1, 1, 0, 0, 0, 0, 0, 0, 0}, []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}},
		{1, 0, [16]byte{0, 2, 1, 3, 3, 2, 4, 3, 5, 5, 4, 4, 0, 0, 1, 125}, []byte{
			0x01, 0x02, 0x03, 0x00, 0x04, 0x11, 0x05, 0x12, 0x21, 0x31, 0x41, 0x06, 0x13, 0x51, 0x61, 0x07,
			0x22, 0x71, 0x14, 0x32, 0x81, 0x91, 0xa1, 0x08, 0x23, 0x42, 0xb1, 0xc1, 0x15, 0x52, 0xd1, 0xf0,
			0x24, 0x33, 0x62, 0x72, 0x82, 0x09, 0x0a, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x25, 0x26, 0x27, 0x28,
			0x29, 0x2a, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48, 0x49,
			0x4a, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69,
			0x6a, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78, 0x79, 0x7a, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89,
			0x8a, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98, 0x99, 0x9a, 0xa2, 0xa3, 0xa4, 0xa5, 0xa6, 0xa7,
			0xa8, 0xa9, 0xaa, 0xb2, 0xb3, 0xb4, 0xb5, 0xb6, 0xb7, 0xb8, 0xb9, 0xba, 0xc2, 0xc3, 0xc4, 0xc5,
			0xc6, 0xc7, 0xc8, 0xc9, 0xca, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7, 0xd8, 0xd9, 0xda, 0xe1, 0xe2,
			0xe3, 0xe4, 0xe5, 0xe6, 0xe7, 0xe8, 0xe9, 0xea, 0xf1, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8,
			0xf9, 0xfa,
		}},
		{0, 1, [16]byte{0, 3, 1, 1, 1, 1, 1, 1, 1, 1, 1, 0, 0, 0, 0, 0}, []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}},
		{1, 1, [16]byte{0, 2, 1, 2, 4, 4, 3, 4, 7, 5, 4, 4, 0, 1, 2, 119}, []byte{
			0x00, 0x01, 0x02, 0x03, 0x11, 0x04, 0x05, 0x21, 0x31, 0x06, 0x12, 0x41, 0x51, 0x07, 0x61, 0x71,
			0x13, 0x22, 0x32, 0x81, 0x08, 0x14, 0x42, 0x91, 0xa1, 0xb1, 0xc1, 0x09, 0x23, 0x33, 0x52, 0xf0,
			0x15, 0x62, 0x72, 0xd1, 0x0a, 0x16, 0x24, 0x34, 0xe1, 0x25, 0xf1, 0x17, 0x18, 0x19, 0x1a, 0x26,
			0x27, 0x28, 0x29, 0x2a, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x43, 0x44, 0x45, 0x46, 0x47, 0x48,
			0x49, 0x4a, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5a, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68,
			0x69, 0x6a, 0x73, 0x74, 0x75, 0x76, 0x77, 0x78, 0x79, 0x7a, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87,
			0x88, 0x89, 0x8a, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98, 0x99, 0x9a, 0xa2, 0xa3, 0xa4, 0xa5,
			0xa6, 0xa7, 0xa8, 0xa9, 0xaa, 0xb2, 0xb3, 0xb4, 0xb5, 0xb6, 0xb7, 0xb8, 0xb9, 0xba, 0xc2, 0xc3,
			0xc4, 0xc5, 0xc6, 0xc7, 0xc8, 0xc9, 0xca, 0xd2, 0xd3, 0xd4, 0xd5, 0xd6, 0xd7, 0xd8, 0xd9, 0xda,
			0xe2, 0xe3, 0xe4, 0xe5, 0xe6, 0xe7, 0xe8, 0xe9, 0xea, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8,
			0xf9, 0xfa,
		}},
	}
	var body []byte
	for _, tb := range tables {
		body = append(body, tb.class<<4|tb.id)
		body = append(body, tb.bits[:]...)
		body = append(body, tb.vals...)
	}
	n := len(body) + 2
	return append([]byte{0xFF, 0xC4, byte(n >> 8), byte(n)}, body...)
}()
