package main

import (
	"testing"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

func frames(items []any) []protocol.MediaItem {
	var out []protocol.MediaItem
	for _, it := range items {
		out = append(out, it.(protocol.MediaItem))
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
	items, used := q.items(2*(100+mediaItemSize), 1<<20, 100)
	if got := frames(items); len(got) != 2 || got[0].TS != 0 || got[1].TS != 50 || used != 2*(100+mediaItemSize) ||
		got[0].T != protocol.ItemMedia {
		t.Fatalf("within the room: %+v", got)
	}
	// One too big for a whole message goes in none: dropped, counted.
	q.put(a, 1, 150, true, make([]byte, 5000))
	q.put(a, 1, 200, true, make([]byte, 100))
	items, _ = q.items(1<<20, 1000, 1)
	if got := frames(items); len(got) != 1 || got[0].TS != 100 || got[0].Dropped != 0 {
		t.Fatalf("most 1: %+v", got)
	}
	items, _ = q.items(1<<20, 1000, 100)
	if got := frames(items); len(got) != 1 || got[0].TS != 200 || got[0].Dropped != 1 {
		t.Fatalf("after the drop: %+v", got)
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
