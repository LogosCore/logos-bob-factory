package main

import (
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// fakeMic gives frames of silence as fast as it is read, a little at a
// time, until closed (then io.EOF), or fails after fail reads.
type fakeMic struct {
	mu     sync.Mutex
	closed bool
	reads  int
	fail   int
}

func (m *fakeMic) Read(b []byte) (int, error) {
	time.Sleep(time.Millisecond)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	if m.closed {
		return 0, io.EOF
	}
	if m.fail > 0 && m.reads > m.fail {
		return 0, errors.New("boom")
	}
	return min(len(b), 800), nil
}

func (m *fakeMic) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

func (m *fakeMic) Name() string { return "Fake mic" }

func withMic(t *testing.T, open func(string, int, int) (micSource, error)) {
	t.Helper()
	was := openMic
	openMic = open
	t.Cleanup(func() { openMic = was })
}

// mediaOf splits a message's items: its result parts and its media items.
func mediaOf(items []any) (parts []protocol.ResultItem, media []protocol.MediaItem) {
	for _, it := range items {
		switch v := it.(type) {
		case protocol.ResultItem:
			parts = append(parts, v)
		case protocol.MediaItem:
			// Its frames, one each: a track's further frames beside its
			// item's own too.
			media = append(media, v.Frames()...)
		}
	}
	return parts, media
}

// A microphone task: its first part names one pcm_s16le track; its frames
// wait until that part is delivered, then go a frame each 50 ms of the
// stream's time, never again when a message fails; a cancel ends it.
func TestMicrophoneOp(t *testing.T) {
	mic := &fakeMic{}
	var asked []any
	withMic(t, func(device string, rate, channels int) (micSource, error) {
		asked = []any{device, rate, channels}
		return mic, nil
	})
	r := newRunner(description{Ops: []uint64{opMicrophone}}, &schedule{interval: time.Second})
	id := []byte("0123456789abcdef")
	r.start(protocol.TaskItem{T: protocol.ItemTask, Task: id, Cmd: opMicrophone, Args: protocol.Args{microphoneRate: "16000", microphoneDevice: "usb"}})
	time.Sleep(100 * time.Millisecond)

	items := r.outgoing()
	parts, media := mediaOf(items)
	if len(parts) != 1 || parts[0].Seq != 0 || len(media) != 0 {
		t.Fatalf("first message: parts %v, media %d", parts, len(media))
	}
	if r.media.pending() {
		t.Fatal("frames may go before the stream's first part was delivered")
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
	if s.Title != "Microphone" || len(s.Tracks) != 1 || tr.ID != 1 || tr.Codec != protocol.CodecPCMS16LE || tr.Rate != 16000 ||
		tr.Channels != 1 || tr.Label != "Fake mic" {
		t.Fatalf("stream %+v", s)
	}
	if asked[0] != "usb" || asked[1] != 16000 || asked[2] != 1 {
		t.Fatalf("opened with %v", asked)
	}
	r.delivered(items)
	if !r.media.pending() || !r.pending() {
		t.Fatal("no frame to go once the first part was delivered")
	}

	items = r.outgoing()
	_, media = mediaOf(items)
	if len(media) < 2 {
		t.Fatalf("%d frames", len(media))
	}
	for i, f := range media {
		if err := f.Validate(); err != nil {
			t.Fatal(err)
		}
		if string(f.Task) != string(id) || f.Track != 1 || !f.Key || len(f.Payload) != 1600 || f.TS != uint64(i*50) {
			t.Fatalf("frame %d: track %d, ts %d, key %v, %d bytes", i, f.Track, f.TS, f.Key, len(f.Payload))
		}
	}
	// A message that fails goes again without its frames.
	r.failed(items)
	r.mu.Lock()
	again := r.inflight
	r.mu.Unlock()
	if _, m := mediaOf(again); len(m) != 0 {
		t.Fatalf("%d frames to go again", len(m))
	}
	r.delivered(r.outgoing())

	r.mu.Lock()
	r.tasks[0].cancel()
	r.mu.Unlock()
	if task := waitEnd(t, r, 3*time.Second); !task.ok || task.err != "" {
		t.Fatalf("cancelled: ok %v, %q", task.ok, task.err)
	}
	if !mic.closed {
		t.Fatal("the microphone is open")
	}
	// The done part ends the stream: no frame of it is left.
	r.delivered(r.outgoing())
	if r.media.pending() {
		t.Fatal("frames of an ended stream wait")
	}
}

// A microphone that cannot open, or stops, fails the task, saying why; so
// do params that do not fit.
func TestMicrophoneFails(t *testing.T) {
	withMic(t, func(string, int, int) (micSource, error) { return nil, errors.New("no sound server") })
	if _, task := runOp(t, opMicrophone, nil); task.ok || task.err != "no sound server" {
		t.Fatalf("not opened: ok %v, %q", task.ok, task.err)
	}
	withMic(t, func(string, int, int) (micSource, error) { return &fakeMic{fail: 5}, nil })
	if _, task := runOp(t, opMicrophone, nil); task.ok || task.err != "the microphone stopped: boom" {
		t.Fatalf("stopped: ok %v, %q", task.ok, task.err)
	}
	withMic(t, func(string, int, int) (micSource, error) { return &fakeMic{}, nil })
	if _, task := runOp(t, opMicrophone, protocol.Args{microphoneFor: uint64(150)}); !task.ok {
		t.Fatalf("for 150 ms: %q", task.err)
	}
	for _, args := range []protocol.Args{{microphoneRate: "11025"}, {microphoneRate: "fast"}, {microphoneChannels: "3"}, {microphoneChannels: uint64(0), microphoneRate: uint64(7)}} {
		if _, task := runOp(t, opMicrophone, args); task.ok || task.err == "" {
			t.Fatalf("%v: ok %v, %q", args, task.ok, task.err)
		}
	}
}

func TestMicArgs(t *testing.T) {
	rate, ch, dev, after, err := micArgs(protocol.Args{microphoneRate: "48000", microphoneChannels: "2", microphoneDevice: "Mic", microphoneFor: uint64(2000)})
	if err != nil || rate != 48000 || ch != 2 || dev != "Mic" || after != 2*time.Second {
		t.Fatalf("%d %d %q %v %v", rate, ch, dev, after, err)
	}
	rate, ch, _, after, err = micArgs(protocol.Args{microphoneRate: uint64(8000), microphoneChannels: uint64(1)})
	if err != nil || rate != 8000 || ch != 1 || after != 0 {
		t.Fatalf("numbers: %d %d %v %v", rate, ch, after, err)
	}
	if rate, ch, _, _, err = micArgs(protocol.Args{microphoneRate: ""}); err != nil || rate != 16000 || ch != 1 {
		t.Fatalf("defaults: %d %d %v", rate, ch, err)
	}
}

// A frame's time: the samples' clock, moved on to the wall's when that
// runs a second ahead.
func TestMicClock(t *testing.T) {
	t0 := time.Unix(100, 0)
	c := micClock{start: t0, rate: 1000}
	got := []uint64{c.next(50, t0), c.next(50, t0), c.next(50, t0.Add(900*time.Millisecond))}
	got = append(got, c.next(50, t0.Add(5*time.Second)), c.next(50, t0.Add(5*time.Second)))
	if want := []uint64{0, 50, 100, 4950, 5000}; !equalU64(got, want) {
		t.Fatalf("times %v, want %v", got, want)
	}
}

func equalU64(a, b []uint64) bool {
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

func TestPickMicInput(t *testing.T) {
	inputs := []micInput{
		{name: "alsa_input.usb-Blue_Yeti", description: "Yeti Stereo Microphone"},
		{name: "alsa_input.pci.Mic1", description: "Digital Microphone"},
		{name: "alsa_output.pci.Speaker.monitor", description: "Monitor of Speaker"},
		{name: "Microphone (Realtek Audio)"},
	}
	for device, want := range map[string]int{"": -1, "yeti": 0, "DIGITAL MICROPHONE": 1, "monitor": 2, "realtek": 3,
		"alsa_input.pci.mic1": 1} {
		if i, err := pickMicInput(inputs, device); err != nil || i != want {
			t.Errorf("%q: %d, %v; want %d", device, i, err, want)
		}
	}
	if _, err := pickMicInput(inputs, "microphone"); err == nil || !strings.HasPrefix(err.Error(), `3 inputs match "microphone": `) ||
		!strings.Contains(err.Error(), `"Yeti Stereo Microphone" (alsa_input.usb-Blue_Yeti)`) || !strings.Contains(err.Error(), `"Microphone (Realtek Audio)"`) {
		t.Errorf("more than one: %v", err)
	}
	if _, err := pickMicInput(inputs, "webcam"); err == nil || !strings.Contains(err.Error(), `no input matches "webcam"; the host's are: `) ||
		!strings.Contains(err.Error(), "Monitor of Speaker") {
		t.Errorf("none: %v", err)
	}
	if _, err := pickMicInput(nil, "x"); err == nil {
		t.Error("no input at all")
	}
}

func TestMicLabel(t *testing.T) {
	if micLabel("") != "Microphone" || micLabel("USB") != "USB" {
		t.Fatal("label")
	}
	long := strings.Repeat("é", 70)
	if l := micLabel(long); len(l) > 120 || !strings.HasPrefix(long, l) || len(l) != 120 {
		t.Fatalf("cut to %d bytes", len(l))
	}
}
