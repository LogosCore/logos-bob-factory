package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// frames are the frames items carry, one each: a track's further frames
// beside its item's own (More) too.
func frames(items []any) []protocol.MediaItem {
	var out []protocol.MediaItem
	for _, it := range items {
		out = append(out, it.(protocol.MediaItem).Frames()...)
	}
	return out
}

// Frames go once their task's stream is open, oldest first, within the
// room given; each counts the frames of its track dropped before it.
func TestMediaQueue(t *testing.T) {
	wakes := 0
	q := newMediaQueue(func() { wakes++ })
	a, b := []byte("aaaaaaaaaaaaaaaa"), []byte("bbbbbbbbbbbbbbbb")
	q.put(a, 1, 0, true, make([]byte, 100))
	q.put(b, 1, 0, true, make([]byte, 100))
	if q.pending() || wakes != 0 {
		t.Fatal("frames of no open stream may go")
	}
	if items, _ := q.items(1<<20, 1<<20, 100); len(items) != 0 {
		t.Fatalf("%d frames of no open stream", len(items))
	}
	q.opened(a)
	if !q.pending() || wakes != 1 {
		t.Fatalf("open: pending %v, wakes %d", q.pending(), wakes)
	}
	q.put(a, 1, 50, true, make([]byte, 100))
	q.put(a, 1, 100, true, make([]byte, 100))
	// The track's second frame goes in its first's item (More), a few bytes
	// rather than an item's; the third has no room left.
	items, used := q.items(2*(100+mediaItemSize), 1<<20, 100)
	if got := frames(items); len(items) != 1 || len(got) != 2 || got[0].TS != 0 || got[1].TS != 50 ||
		used != 100+mediaItemSize+100+mediaFrameSize || got[0].T != protocol.ItemMedia {
		t.Fatalf("within the room: %d items, %+v", len(items), got)
	}
	// One over 4 MiB goes in none: dropped, counted in the next item to go.
	q.put(a, 1, 150, true, make([]byte, protocol.MaxMediaPayload+1))
	q.put(a, 1, 200, true, make([]byte, 100))
	items, _ = q.items(1<<20, 1<<20, 1)
	if got := frames(items); len(items) != 1 || len(got) != 2 || got[0].TS != 100 || got[0].Dropped != 1 ||
		got[1].TS != 200 || got[1].Dropped != 0 || len(got[1].Payload) != 100 {
		t.Fatalf("most 1: %+v", got)
	}
	if items, _ = q.items(1<<20, 1<<20, 100); len(items) != 0 {
		t.Fatalf("after the drop: %+v", frames(items))
	}
	// The other task's frame waits; forgotten, it is gone.
	q.forget(b)
	if q.pending() || len(q.frames) != 0 {
		t.Fatalf("forgotten: %d frames", len(q.frames))
	}
}

// A task's frames wait mediaBacklog of its time at most: past it the oldest
// go, a video track's back to its next key frame, and the next frames of a
// track whose frames all went, to its next key frame.
func TestMediaQueueTrims(t *testing.T) {
	q := newMediaQueue(func() {})
	a := []byte("aaaaaaaaaaaaaaaa")
	q.opened(a)
	for ts := uint64(0); ts <= 12000; ts += 1000 {
		q.put(a, 1, ts, true, []byte{1})
	}
	items, _ := q.items(1<<20, 1<<20, 100)
	got := frames(items)
	if len(got) != 11 || got[0].TS != 2000 || got[0].Dropped != 2 || got[1].Dropped != 0 {
		t.Fatalf("audio: %d frames, first %+v", len(got), got[0])
	}

	q.put(a, 2, 20000, true, []byte{1})
	for ts := uint64(21000); ts < 25000; ts += 1000 {
		q.put(a, 2, ts, false, []byte{1})
	}
	q.put(a, 2, 25000, true, []byte{1})
	q.put(a, 2, 30500, false, []byte{1}) // 20000 is past: 21000-24000 go with it
	items, _ = q.items(1<<20, 1<<20, 100)
	got = frames(items)
	if len(got) != 2 || got[0].TS != 25000 || !got[0].Key || got[0].Dropped != 5 {
		t.Fatalf("video: %+v", got)
	}

	// Every frame of the track went: its next ones, to a key frame, go too.
	q.put(a, 3, 40000, false, []byte{1})
	q.put(a, 3, 52000, false, []byte{1})
	q.put(a, 3, 53000, false, []byte{1})
	q.put(a, 3, 54000, true, []byte{1})
	items, _ = q.items(1<<20, 1<<20, 100)
	got = frames(items)
	if len(got) != 1 || got[0].TS != 54000 || got[0].Dropped != 3 {
		t.Fatalf("to the next key frame: %+v", got)
	}

	// And past mediaQueued bytes.
	for ts := uint64(60000); ts < 60005; ts++ {
		q.put(a, 1, ts, true, make([]byte, mediaQueued/4))
	}
	items, _ = q.items(1<<30, 1<<30, 100)
	if got = frames(items); len(got) != 4 || got[0].TS != 60001 || got[0].Dropped != 1 {
		t.Fatalf("bytes: %d frames, first %+v", len(got), got[0].TS)
	}
}

// A frame past the room goes in parts, each within it, the track's next
// frame after its last part; a part no smaller than mediaMinPart (or what
// is left), else it waits; a frame part sent is never trimmed.
func TestMediaQueueParts(t *testing.T) {
	q := newMediaQueue(func() {})
	a := []byte("aaaaaaaaaaaaaaaa")
	q.opened(a)
	q.dropped[mediaKey{string(a), 1}] = 2
	big := make([]byte, 10000)
	for i := range big {
		big[i] = byte(i)
	}
	q.put(a, 1, 0, true, big)
	q.put(a, 1, 10, true, []byte{7})
	const room, full = 5000, 16000 // a part of 4000 at least
	var got []byte
	for n := range 3 {
		items, used := q.items(room, full, 100)
		parts := frames(items)
		if used > room || len(parts) == 0 {
			t.Fatalf("message %d: %d bytes, %d items", n, used, len(parts))
		}
		p := parts[0]
		if p.Size != 10000 || p.Offset != uint64(len(got)) || p.TS != 0 || !p.Key || (p.Dropped != 0) != (n == 0) {
			t.Fatalf("message %d: part %+v", n, p)
		}
		got = append(got, p.Payload...)
		if err := p.Validate(); err != nil {
			t.Fatal(err)
		}
		// The next frame waits for the last part, then goes with it.
		if n < 2 && len(parts) != 1 {
			t.Fatalf("message %d: %d items", n, len(parts))
		}
		if n == 2 && (len(parts) != 2 || parts[1].TS != 10 || parts[1].Size != 0) {
			t.Fatalf("after the last part: %+v", parts[1:])
		}
	}
	if !bytes.Equal(got, big) {
		t.Fatal("the parts are not the frame")
	}

	// Too little room for a part: it waits, and its track's next frame
	// behind it.
	q.put(a, 1, 20, true, big)
	q.put(a, 1, 30, true, []byte{1})
	if items, _ := q.items(1000, full, 100); len(items) != 0 {
		t.Fatalf("%+v in 1000 bytes", frames(items))
	}
	items, _ := q.items(room, full, 100)
	if p := frames(items); len(p) != 1 || p[0].Offset != 0 {
		t.Fatalf("%+v", p)
	}
	// Part sent, it stays past the backlog; the frames after it go.
	q.put(a, 1, 30+mediaBacklog+1, true, []byte{1})
	if len(q.frames) != 2 || q.frames[0].TS != 20 {
		t.Fatalf("trimmed a frame part sent: %d frames", len(q.frames))
	}
}

// Frames dropped while none goes: their count alone, at most once a
// mediaReportEvery a track, only once the stream is open.
func TestMediaQueueCountsAlone(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	wakes := 0
	q := newMediaQueue(func() { wakes++ })
	q.now = func() time.Time { return now }
	a := []byte("aaaaaaaaaaaaaaaa")
	huge := make([]byte, protocol.MaxMediaPayload+1)
	q.put(a, 1, 0, true, huge)
	if q.pending() || wakes != 0 {
		t.Fatal("a count of no open stream")
	}
	q.opened(a)
	if !q.pending() || wakes != 1 {
		t.Fatalf("open: pending %v, wakes %d", q.pending(), wakes)
	}
	q.put(a, 1, 100, true, huge)
	items, _ := q.items(1<<20, 1<<20, 100)
	got := frames(items)
	if len(got) != 1 || got[0].Dropped != 2 || len(got[0].Payload) != 0 || got[0].Track != 1 {
		t.Fatalf("count: %+v", got)
	}
	if err := got[0].Validate(); err != nil {
		t.Fatal(err)
	}
	q.put(a, 1, 200, true, huge)
	if q.pending() {
		t.Fatal("a count again within a second")
	}
	now = now.Add(mediaReportEvery)
	q.put(a, 1, 300, true, huge)
	items, _ = q.items(1<<20, 1<<20, 100)
	if got = frames(items); len(got) != 1 || got[0].Dropped != 2 {
		t.Fatalf("a second on: %+v", got)
	}
	// A frame that goes carries the count: none alone.
	now = now.Add(mediaReportEvery)
	q.put(a, 1, 400, true, huge)
	q.put(a, 1, 500, true, []byte{1})
	items, _ = q.items(1<<20, 1<<20, 100)
	if got = frames(items); len(got) != 1 || got[0].Dropped != 1 || len(got[0].Payload) != 1 {
		t.Fatalf("with a frame: %+v", got)
	}
}

// A track's small frames go in one item (its first's, the rest in More), a
// few bytes each rather than an item's; another track's in its own; a
// frame older than the one before starts an item of its own.
func TestMediaQueueFramesInOneItem(t *testing.T) {
	q := newMediaQueue(func() {})
	a := []byte("aaaaaaaaaaaaaaaa")
	q.opened(a)
	for i := range 50 {
		q.put(a, 1, uint64(i*20), true, make([]byte, 80)) // 20 ms of opus each
	}
	q.put(a, 2, 0, true, make([]byte, 5000)) // a video frame
	q.put(a, 1, 500, true, make([]byte, 80)) // late: before the last's 980
	items, used := q.items(1<<20, 1<<20, 100)
	got := frames(items)
	if len(items) != 3 || len(got) != 52 {
		t.Fatalf("%d items, %d frames", len(items), len(got))
	}
	audio := items[0].(protocol.MediaItem)
	if audio.Track != 1 || len(audio.More) != 49 || audio.More[0].Delta != 20 || got[49].TS != 980 {
		t.Fatalf("the audio item: track %d, %d more", audio.Track, len(audio.More))
	}
	if items[1].(protocol.MediaItem).Track != 2 || items[2].(protocol.MediaItem).TS != 500 {
		t.Fatalf("the video and the late frame: %+v %+v", items[1].(protocol.MediaItem).Track, items[2].(protocol.MediaItem).TS)
	}
	if want := 51*80 + 5000 + 3*mediaItemSize + 49*mediaFrameSize; used != want {
		t.Fatalf("used %d, want %d", used, want)
	}
	// What it costs on the wire: 50 audio frames in one item, against an
	// item each.
	one, _ := protocol.MarshalCBOR(audio)
	alone := 0
	for _, f := range audio.Frames() {
		b, _ := protocol.MarshalCBOR(f)
		alone += len(b)
	}
	if len(one) >= alone-50*20 {
		t.Fatalf("50 frames: %d bytes in one item, %d alone", len(one), alone)
	}
}
