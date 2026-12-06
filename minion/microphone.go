package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// microphone streams what the host's microphone hears (docs:
// contracts/task-results-and-actions, media_stream): one audio track of
// 16-bit samples (pcm_s16le, plain Go: no encoder), a frame each
// micFrameMs, until the task is stopped or its time is up (either ends it
// ok). Linux: the sound server (PulseAudio, or PipeWire's pulse), as the
// minion's user; Windows: waveIn. Its frames go as media items (media.go), the oldest
// dropped when the link does not carry them.

// micFrameMs is how much sound a frame carries, in milliseconds.
const micFrameMs = 50

// micRates are the sample rates a microphone task may ask for: voice's to a
// CD's.
var micRates = []int{8000, 16000, 24000, 44100, 48000}

// micSource is an open microphone: Read gives its samples as they come
// (interleaved, 16-bit little-endian, at the rate and channels asked);
// Close stops it, and a Read waiting returns.
type micSource interface {
	io.ReadCloser
	// Name is the input's, as the host says it.
	Name() string
}

// openMic opens the host's microphone (microphone_*.go): device, a part of
// an input's name (none: the host's default).
var openMic = openHostMic

// micClock turns the samples read into a frame's time, in milliseconds
// from the stream's start: the samples' own clock, which plays without
// gaps, moved on to the wall's when that runs a second ahead (the sound
// server dropped samples, the host slept).
type micClock struct {
	start   time.Time
	rate    int
	samples int64
	skipped int64
}

func (c *micClock) next(n int, now time.Time) uint64 {
	ms := (c.samples*1000)/int64(c.rate) + c.skipped
	if wall := now.Sub(c.start).Milliseconds() - micFrameMs; wall-ms > 1000 {
		c.skipped += wall - ms
		ms = wall
	}
	c.samples += int64(n)
	return uint64(max(ms, 0))
}

// micInput is one of the host's inputs: its name, and how the host
// describes it (none: its name alone).
type micInput struct{ name, description string }

// pickMicInput finds the input device names: its name or description the
// same (any case), else the one whose name or description holds it; -1
// when device is none (the host's default). More than one, or none, is an
// error naming them (none: every input).
func pickMicInput(inputs []micInput, device string) (int, error) {
	if device == "" {
		return -1, nil
	}
	d := strings.ToLower(device)
	for i, in := range inputs {
		if strings.ToLower(in.name) == d || strings.ToLower(in.description) == d {
			return i, nil
		}
	}
	var found []int
	for i, in := range inputs {
		if strings.Contains(strings.ToLower(in.name), d) || strings.Contains(strings.ToLower(in.description), d) {
			found = append(found, i)
		}
	}
	if len(found) == 1 {
		return found[0], nil
	}
	what := fmt.Sprintf("%d inputs match %q", len(found), device)
	if len(found) == 0 {
		what = fmt.Sprintf("no input matches %q; the host's are", device)
		for i := range inputs {
			found = append(found, i)
		}
	}
	if len(found) == 0 {
		return -1, fmt.Errorf("no input matches %q: the host has none", device)
	}
	names := make([]string, 0, len(found))
	for _, i := range found {
		in := inputs[i]
		if in.description == "" || in.description == in.name {
			names = append(names, strconv.Quote(in.name))
		} else {
			names = append(names, fmt.Sprintf("%q (%s)", in.description, in.name))
		}
	}
	slices.Sort(names)
	return -1, fmt.Errorf("%s: %s", what, strings.Join(names, ", "))
}

// micLabel is the track's label: the input's name, cut to fit.
func micLabel(name string) string {
	if name == "" {
		return "Microphone"
	}
	for len(name) > 120 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name
}

// micArgs reads a microphone task's params: the rate (one of micRates,
// 16000 by default), channels (1 or 2), the device, and for how long.
func micArgs(args protocol.Args) (rate, channels int, device string, stopAfter time.Duration, err error) {
	rate, channels = 16000, 1
	if n, ok, err := micNumber(args, microphoneRate, "rate"); err != nil {
		return 0, 0, "", 0, err
	} else if ok {
		rate = n
	}
	if !slices.Contains(micRates, rate) {
		return 0, 0, "", 0, errors.New("rate is one of 8000, 16000, 24000, 44100 and 48000 Hz")
	}
	if n, ok, err := micNumber(args, microphoneChannels, "channels"); err != nil {
		return 0, 0, "", 0, err
	} else if ok {
		channels = n
	}
	if channels != 1 && channels != 2 {
		return 0, 0, "", 0, errors.New("channels is 1 or 2")
	}
	device, _ = protocol.ArgString(args, microphoneDevice)
	stopAfter, _ = protocol.ArgDuration(args, microphoneFor)
	return rate, channels, device, stopAfter, nil
}

// micNumber reads a number param an enum sends as a string ("16000"), or
// as a number; false when it is not there (or empty).
func micNumber(args protocol.Args, key uint64, what string) (int, bool, error) {
	if s, ok := protocol.ArgString(args, key); ok {
		if s == "" {
			return 0, false, nil
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, false, fmt.Errorf("%s is a number: %q", what, s)
		}
		return n, true, nil
	}
	n, ok := protocol.ArgInt(args, key)
	return int(n), ok, nil
}

// microphone runs a microphone stream.
func (r *runner) microphone(ctx context.Context, t *task, args protocol.Args) {
	rate, channels, device, stopAfter, err := micArgs(args)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	src, err := openMic(device, rate, channels)
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	r.write(t, nil, protocol.MediaStream{Title: "Microphone", Tracks: []protocol.MediaTrack{{
		ID: 1, Kind: protocol.MediaAudio, Codec: protocol.CodecPCMS16LE, Label: micLabel(src.Name()),
		Rate: uint64(rate), Channels: uint64(channels),
	}}})

	// The reader cuts what the source gives into frames, until the source
	// is closed or fails.
	frame := rate * channels * 2 * micFrameMs / 1000
	read := make(chan error, 1)
	go func() {
		clock := micClock{start: time.Now(), rate: rate}
		buf := make([]byte, 0, frame)
		chunk := make([]byte, frame)
		for {
			n, err := src.Read(chunk)
			for b := chunk[:n]; len(b) > 0; {
				take := min(frame-len(buf), len(b))
				buf, b = append(buf, b[:take]...), b[take:]
				if len(buf) == frame {
					r.media.put(t.id, 1, clock.next(frame/2/channels, time.Now()), true, buf)
					buf = make([]byte, 0, frame)
				}
			}
			if err != nil {
				read <- err
				return
			}
		}
	}()

	var deadline <-chan time.Time
	if stopAfter > 0 {
		timer := time.NewTimer(stopAfter)
		defer timer.Stop()
		deadline = timer.C
	}
	// Stopped, or its time is up: either is how a stream ends, ok (docs: a
	// tunnel's Stop); a source that fails ends it failed.
	var why string
	ok := true
	select {
	case <-ctx.Done():
	case <-deadline:
	case err := <-read:
		ok = false
		why = "the microphone stopped: " + err.Error()
		if errors.Is(err, io.EOF) {
			why = "the microphone stopped"
		}
		read <- err
	}
	if err := src.Close(); err != nil {
		log.Printf("task %x: microphone: close: %v", t.id[:4], err)
	}
	<-read
	r.end(t, ok, nil, why)
}
