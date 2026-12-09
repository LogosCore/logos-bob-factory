package main

import (
	"log"
	"slices"
	"sync"
	"time"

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
//   - a frame past the room a message has goes in parts, as many messages
//     as it takes, a track's frames in order: a frame part sent is never
//     dropped here, and the track's next frames wait for its last part;
//   - a task's frames wait mediaBacklog of the stream's time at most, and
//     mediaQueued bytes: past either, the oldest are dropped (a video
//     track's back to its next key frame) and counted in the track's next
//     item's dropped; a frame over protocol.MaxMediaPayload is dropped as
//     it comes;
//   - a track whose frames are dropped while none goes sends the count
//     alone (an item with no payload), mediaReportEvery at most;
//   - a message that fails is sent again without them, and a task whose
//     done part went has none left.

const (
	// mediaBacklog is how much of a stream's time waits at most, in
	// milliseconds: live media wants the newest frame.
	mediaBacklog = 10_000
	// mediaQueued is how many bytes of a task's frames wait at most.
	mediaQueued = 4 << 20
	// mediaItemSize is what a media item takes besides its payload (a
	// part's offset and size too).
	mediaItemSize = 64
	// mediaFrameSize is what a further frame takes in its track's item
	// (protocol.MediaItem.More) besides its payload: a few bytes rather
	// than an item's.
	mediaFrameSize = 16
	// mediaMinPart is the least a part carries, where a message has the
	// room (a connection that carries less: a quarter of its message):
	// below it, a frame waits for a message with more room.
	mediaMinPart = 16 << 10
	// mediaReportEvery is how often a track's drops go as a count alone at
	// most.
	mediaReportEvery = time.Second
)

type mediaKey struct {
	task  string
	track uint64
}

// mediaFrame is a frame waiting to go: sent its bytes already gone, in
// parts.
type mediaFrame struct {
	protocol.MediaItem
	sent int
}

// mediaQueue is a session's frames waiting to go.
type mediaQueue struct {
	mu     sync.Mutex
	frames []mediaFrame
	// open are the tasks whose first part was delivered: their frames go.
	open map[string]bool
	// dropped counts each track's frames dropped since its last sent;
	// skip, a video track's frames dropped until its next key frame;
	// reported, when its count last went alone; told, the reasons the log
	// said already, by task.
	dropped  map[mediaKey]uint64
	skip     map[mediaKey]bool
	reported map[mediaKey]time.Time
	told     map[string]map[string]bool
	wake     func()
	now      func() time.Time
}

func newMediaQueue(wake func()) *mediaQueue {
	return &mediaQueue{open: map[string]bool{}, dropped: map[mediaKey]uint64{}, skip: map[mediaKey]bool{},
		reported: map[mediaKey]time.Time{}, told: map[string]map[string]bool{}, wake: wake, now: time.Now}
}

// put queues a frame of task's track; key: it decodes alone.
func (q *mediaQueue) put(task []byte, track, ts uint64, key bool, payload []byte) {
	if len(payload) == 0 {
		return
	}
	q.mu.Lock()
	k := mediaKey{string(task), track}
	if len(payload) > protocol.MaxMediaPayload {
		q.dropLocked(k, "a frame over 4 MiB")
		if key {
			// The next frames decode without it.
			delete(q.skip, k)
		} else {
			q.skip[k] = true
		}
		due := q.open[k.task] && q.reportDueLocked(k)
		q.mu.Unlock()
		if due {
			q.wake()
		}
		return
	}
	if q.skip[k] && !key {
		q.dropped[k]++
		q.mu.Unlock()
		return
	}
	delete(q.skip, k)
	q.frames = append(q.frames, mediaFrame{MediaItem: protocol.MediaItem{T: protocol.ItemMedia, Task: task, Track: track, TS: ts, Key: key,
		Payload: payload}})
	q.trimLocked(string(task), ts)
	open := q.open[string(task)]
	q.mu.Unlock()
	if open {
		q.wake()
	}
}

// dropLocked counts a frame of k dropped, the log saying why once a task.
func (q *mediaQueue) dropLocked(k mediaKey, why string) {
	q.dropped[k]++
	if q.told[k.task] == nil {
		q.told[k.task] = map[string]bool{}
	}
	if !q.told[k.task][why] {
		q.told[k.task][why] = true
		log.Printf("task %x: media: track %d: frames dropped: %s", []byte(k.task)[:min(4, len(k.task))], k.track, why)
	}
}

// reportDueLocked: k has drops to count and its last count alone went
// mediaReportEvery ago or more.
func (q *mediaQueue) reportDueLocked(k mediaKey) bool {
	return q.dropped[k] > 0 && q.now().Sub(q.reported[k]) >= mediaReportEvery
}

// trimLocked drops a task's oldest frames past mediaBacklog (newest being
// its newest frame's time) or mediaQueued; never one part sent.
func (q *mediaQueue) trimLocked(task string, newest uint64) {
	bytes := 0
	for _, f := range q.frames {
		if string(f.Task) == task {
			bytes += len(f.Payload) - f.sent
		}
	}
	for {
		i := slices.IndexFunc(q.frames, func(f mediaFrame) bool { return string(f.Task) == task && f.sent == 0 })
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
		q.dropLocked(k, "more waiting than the connection carries")
		// A video track's next frames, to its next key frame, decode with
		// none of it: they go too.
		for {
			j := slices.IndexFunc(q.frames, func(g mediaFrame) bool { return string(g.Task) == task && g.Track == f.Track })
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
	waiting := slices.ContainsFunc(q.frames, func(f mediaFrame) bool { return string(f.Task) == string(task) })
	for k := range q.dropped {
		waiting = waiting || (k.task == string(task) && q.reportDueLocked(k))
	}
	q.mu.Unlock()
	if waiting {
		q.wake()
	}
}

// forget drops a task's frames and state: its done part went.
func (q *mediaQueue) forget(task []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.frames = slices.DeleteFunc(q.frames, func(f mediaFrame) bool { return string(f.Task) == string(task) })
	delete(q.open, string(task))
	delete(q.told, string(task))
	for k := range q.dropped {
		if k.task == string(task) {
			delete(q.dropped, k)
		}
	}
	for k := range q.skip {
		if k.task == string(task) {
			delete(q.skip, k)
		}
	}
	for k := range q.reported {
		if k.task == string(task) {
			delete(q.reported, k)
		}
	}
}

// pending: a frame, a part or a count alone may go.
func (q *mediaQueue) pending() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if slices.ContainsFunc(q.frames, func(f mediaFrame) bool { return q.open[string(f.Task)] }) {
		return true
	}
	for k := range q.dropped {
		if q.open[k.task] && q.reportDueLocked(k) {
			return true
		}
	}
	return false
}

// items takes what may go, oldest first, within room bytes and most
// items; how many bytes they take. A frame past what room leaves goes in
// parts (full: a whole message's room, which sets the least a part
// carries); then the counts alone of tracks no item carried.
func (q *mediaQueue) items(room, full, most int) ([]any, int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []any
	used := 0
	minPart := min(mediaMinPart, full/4)
	// blocked: a track whose frame did not go whole, so its later frames
	// wait; carried: a track an item carried (its count with it).
	blocked := map[mediaKey]bool{}
	carried := map[mediaKey]bool{}
	// whole: each track's item of a frame whole in out (its place), and
	// its last frame's time: the track's next frames whole go in its More,
	// a few bytes each rather than an item (audio's small frames).
	whole := map[mediaKey]int{}
	lastTS := map[mediaKey]uint64{}
	kept := q.frames[:0]
	for _, f := range q.frames {
		k := mediaKey{string(f.Task), f.Track}
		left := len(f.Payload) - f.sent
		if !q.open[k.task] || blocked[k] {
			kept = append(kept, f)
			continue
		}
		if j, ok := whole[k]; ok && f.sent == 0 && f.TS >= lastTS[k] && used+left+mediaFrameSize <= room {
			if prev := out[j].(protocol.MediaItem); len(prev.More)+1 < protocol.MaxMediaFrames {
				// Whole, beside the track's frame before in its item: no item
				// more.
				prev.More = append(prev.More, protocol.MediaFrame{Delta: f.TS - lastTS[k], Key: f.Key, Payload: f.Payload})
				out[j], lastTS[k] = prev, f.TS
				used += left + mediaFrameSize
				continue
			}
		}
		if len(out) >= most {
			kept = append(kept, f)
			continue
		}
		it := f.MediaItem
		if f.sent == 0 && used+left+mediaItemSize <= room {
			// Whole.
			it.Dropped = q.dropped[k]
			delete(q.dropped, k)
			out = append(out, it)
			whole[k], lastTS[k] = len(out)-1, f.TS
			used += left + mediaItemSize
			carried[k] = true
			continue
		}
		n := min(left, room-used-mediaItemSize)
		if n < min(minPart, left) {
			blocked[k] = true
			kept = append(kept, f)
			continue
		}
		it.Payload = f.Payload[f.sent : f.sent+n]
		it.Offset, it.Size = uint64(f.sent), uint64(len(f.Payload))
		if f.sent == 0 {
			it.Dropped = q.dropped[k]
			delete(q.dropped, k)
		}
		out = append(out, it)
		used += n + mediaItemSize
		carried[k] = true
		// The track's frames after a part go in items of their own.
		delete(whole, k)
		f.sent += n
		if f.sent < len(f.Payload) {
			blocked[k] = true
			kept = append(kept, f)
		}
	}
	clear(q.frames[len(kept):])
	q.frames = kept
	// Drops no item carried go alone.
	for k, n := range q.dropped {
		if carried[k] || !q.open[k.task] || !q.reportDueLocked(k) || len(out) >= most || used+mediaItemSize > room {
			continue
		}
		out = append(out, protocol.MediaItem{T: protocol.ItemMedia, Task: []byte(k.task), Track: k.track, Dropped: n})
		used += mediaItemSize
		delete(q.dropped, k)
		q.reported[k] = q.now()
	}
	return out, used
}

// isMedia: an item is a media item, which never goes again.
func isMedia(it any) bool {
	_, ok := it.(protocol.MediaItem)
	return ok
}
