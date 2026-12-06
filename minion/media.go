package main

import (
	"slices"
	"sync"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// Live media's frames (docs: contracts/minion-messages/media/): a command
// whose result is a media stream (the microphone's) puts each frame it
// captures here, and they go as media items, once each, never again:
//
//   - only once the task's first part (its tracks) was delivered: core
//     drops a frame of a stream it has not opened;
//   - in the loop's messages, before the result parts (a task's done part
//     after its last frames), in half the room at most; and over a
//     connection kept open in side messages too, as a tunnel's items;
//   - a task's frames wait mediaBacklog of the stream's time at most, and
//     mediaQueued bytes: past either, the oldest are dropped (a video
//     track's back to its next key frame) and counted in the track's next
//     frame's dropped;
//   - a message that fails is sent again without them, and a task whose
//     done part went has none left.

const (
	// mediaBacklog is how much of a stream's time waits at most, in
	// milliseconds: live media wants the newest frame.
	mediaBacklog = 10_000
	// mediaQueued is how many bytes of a task's frames wait at most.
	mediaQueued = 4 << 20
	// mediaItemSize is what a media item takes besides its payload.
	mediaItemSize = 48
)

type mediaKey struct {
	task  string
	track uint64
}

// mediaQueue is a session's frames waiting to go.
type mediaQueue struct {
	mu     sync.Mutex
	frames []protocol.MediaItem
	// open are the tasks whose first part was delivered: their frames go.
	open map[string]bool
	// dropped counts each track's frames dropped since its last sent;
	// skip, a video track's frames dropped until its next key frame.
	dropped map[mediaKey]uint64
	skip    map[mediaKey]bool
	wake    func()
}

func newMediaQueue(wake func()) *mediaQueue {
	return &mediaQueue{open: map[string]bool{}, dropped: map[mediaKey]uint64{}, skip: map[mediaKey]bool{}, wake: wake}
}

// put queues a frame of task's track; key: it decodes alone.
func (q *mediaQueue) put(task []byte, track, ts uint64, key bool, payload []byte) {
	if len(payload) == 0 || len(payload) > protocol.MaxMediaPayload {
		return
	}
	q.mu.Lock()
	k := mediaKey{string(task), track}
	if q.skip[k] && !key {
		q.dropped[k]++
		q.mu.Unlock()
		return
	}
	delete(q.skip, k)
	q.frames = append(q.frames, protocol.MediaItem{T: protocol.ItemMedia, Task: task, Track: track, TS: ts, Key: key, Payload: payload})
	q.trimLocked(string(task), ts)
	open := q.open[string(task)]
	q.mu.Unlock()
	if open {
		q.wake()
	}
}

// trimLocked drops a task's oldest frames past mediaBacklog (newest being
// its newest frame's time) or mediaQueued.
func (q *mediaQueue) trimLocked(task string, newest uint64) {
	bytes := 0
	for _, f := range q.frames {
		if string(f.Task) == task {
			bytes += len(f.Payload)
		}
	}
	for {
		i := slices.IndexFunc(q.frames, func(f protocol.MediaItem) bool { return string(f.Task) == task })
		if i < 0 {
			return
		}
		f := q.frames[i]
		if newest-min(f.TS, newest) <= mediaBacklog && bytes <= mediaQueued {
			return
		}
		bytes -= len(f.Payload)
		q.frames = slices.Delete(q.frames, i, i+1)
		k := mediaKey{task, f.Track}
		q.dropped[k]++
		// A video track's next frames, to its next key frame, decode with
		// none of it: they go too.
		for {
			j := slices.IndexFunc(q.frames, func(g protocol.MediaItem) bool { return string(g.Task) == task && g.Track == f.Track })
			if j < 0 {
				q.skip[k] = true
				break
			}
			if q.frames[j].Key {
				break
			}
			bytes -= len(q.frames[j].Payload)
			q.frames = slices.Delete(q.frames, j, j+1)
			q.dropped[k]++
		}
	}
}

// opened: the task's first part was delivered, so its frames may go.
func (q *mediaQueue) opened(task []byte) {
	q.mu.Lock()
	q.open[string(task)] = true
	waiting := slices.ContainsFunc(q.frames, func(f protocol.MediaItem) bool { return string(f.Task) == string(task) })
	q.mu.Unlock()
	if waiting {
		q.wake()
	}
}

// forget drops a task's frames and state: its done part went.
func (q *mediaQueue) forget(task []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.frames = slices.DeleteFunc(q.frames, func(f protocol.MediaItem) bool { return string(f.Task) == string(task) })
	delete(q.open, string(task))
	for k := range q.dropped {
		if k.task == string(task) {
			delete(q.dropped, k)
			delete(q.skip, k)
		}
	}
}

// pending: a frame may go.
func (q *mediaQueue) pending() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.ContainsFunc(q.frames, func(f protocol.MediaItem) bool { return q.open[string(f.Task)] })
}

// items takes the frames that may go, oldest first, within room bytes and
// most items; how many bytes they take. A frame that would not fit a whole
// message (full) is dropped: it goes in none.
func (q *mediaQueue) items(room, full, most int) ([]any, int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []any
	used := 0
	kept := q.frames[:0]
	for _, f := range q.frames {
		size := len(f.Payload) + mediaItemSize
		k := mediaKey{string(f.Task), f.Track}
		if size > full {
			q.dropped[k]++
			continue
		}
		if !q.open[string(f.Task)] || len(out) >= most || used+size > room {
			kept = append(kept, f)
			continue
		}
		f.Dropped = q.dropped[k]
		delete(q.dropped, k)
		out = append(out, f)
		used += size
	}
	clear(q.frames[len(kept):])
	q.frames = kept
	return out, used
}

// isMedia: an item is a media item, which never goes again.
func isMedia(it any) bool {
	_, ok := it.(protocol.MediaItem)
	return ok
}
