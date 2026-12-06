package main

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// battery watches the host's battery (docs: contracts/task-results-and-actions,
// event_sequence): an event as its level reaches another step (every 10%
// by default), falling or rising, and one as the power source changes (the
// charger plugged in or out), until the task is stopped or its time is up
// (either ends it ok).
// Events the minion cannot send yet (no connection) wait, up to
// batteryPending, the oldest dropped past it and counted.

// batteryPending is how many events wait while a part is still unsent.
const batteryPending = 10000

// The sequence's event types: the factory's choice of what a battery says.
var batteryTypes = []protocol.EventType{
	{Key: "battery_level", Label: "Battery level", Fields: []protocol.TableColumn{
		{Key: "level", Label: "Level", Type: protocol.FieldInt, Unit: "%"},
		{Key: "charging", Label: "Charging", Type: protocol.FieldBool},
	}},
	{Key: "power", Label: "Power source", Fields: []protocol.TableColumn{
		{Key: "source", Label: "Source", Type: protocol.FieldString},
	}},
}

// batteryReading is what the host says of its power: whether it has a
// battery, its level (percent, the batteries' together), whether it
// charges, and where its power comes from ("ac", "battery"; "" unknown).
type batteryReading struct {
	present  bool
	level    int
	charging bool
	source   string
}

// batteryWatch turns readings into events: the level's as it reaches
// another multiple of step, a whole step from the last one it said (so a
// level that wavers about one says it once), the power source's as it
// changes; both at the first reading.
type batteryWatch struct {
	step   int
	mark   int
	source string
	begun  bool
}

func (w *batteryWatch) events(rd batteryReading, at time.Time) [][]any {
	ms := uint64(at.UnixMilli())
	var out [][]any
	level := []any{ms, "battery_level", uint64(rd.level), rd.charging}
	switch {
	case !w.begun:
		w.begun, w.mark = true, rd.level/w.step*w.step
		out = append(out, level)
	case rd.level <= w.mark-w.step:
		w.mark = (rd.level + w.step - 1) / w.step * w.step
		out = append(out, level)
	case rd.level >= w.mark+w.step:
		w.mark = rd.level / w.step * w.step
		out = append(out, level)
	}
	if rd.source != "" && rd.source != w.source {
		w.source = rd.source
		out = append(out, []any{ms, "power", rd.source})
	}
	return out
}

// battery runs a battery monitor.
func (r *runner) battery(ctx context.Context, t *task, args protocol.Args) {
	step, ok := protocol.ArgInt(args, batteryStep)
	if !ok || step < 1 || step > 100 {
		step = 10
	}
	every, ok := protocol.ArgDuration(args, batteryInterval)
	if !ok || every < time.Second {
		every = 5 * time.Second
	}
	stopAfter, _ := protocol.ArgDuration(args, batteryFor)
	rd, err := readBattery()
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	if !rd.present {
		r.end(t, false, nil, "no battery on this host")
		return
	}
	w := batteryWatch{step: int(step)}
	r.write(t, nil, protocol.EventSequence{Title: "Battery", Types: batteryTypes, Events: w.events(rd, time.Now())})

	var pending [][]any
	var dropped uint64
	// flush sends the events waiting as one part, once the last part has
	// gone (or at the end, whatever waits).
	flush := func(last bool) {
		if len(pending) == 0 && dropped == 0 {
			return
		}
		r.mu.Lock()
		unsent := len(t.chunks)
		r.mu.Unlock()
		if unsent > 0 && !last {
			return
		}
		r.write(t, nil, protocol.EventSequence{Events: pending, Dropped: dropped})
		pending, dropped = nil, 0
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	var deadline <-chan time.Time
	if stopAfter > 0 {
		timer := time.NewTimer(stopAfter)
		defer timer.Stop()
		deadline = timer.C
	}
	failing := false
	for {
		select {
		case <-ctx.Done():
			// Stopped: how a monitor ends, ok as a tunnel's Stop.
			flush(true)
			r.end(t, true, nil, "")
			return
		case <-deadline:
			flush(true)
			r.end(t, true, nil, "")
			return
		case now := <-tick.C:
			rd, err := readBattery()
			if err != nil {
				// Said once, until a reading works again.
				if !failing {
					log.Printf("task %x: battery: %v", t.id[:4], err)
					r.write(t, []byte(fmt.Sprintf("%s: the battery does not read: %v\n", now.UTC().Format(time.RFC3339), err)), nil)
				}
				failing = true
				continue
			}
			failing = false
			if !rd.present {
				continue
			}
			pending = append(pending, w.events(rd, now)...)
			if over := len(pending) - batteryPending; over > 0 {
				pending, dropped = pending[over:], dropped+uint64(over)
			}
			flush(false)
		}
	}
}

// parsePowerSupplies reads Linux's power supplies (/sys/class/power_supply,
// as fsys): the batteries' level (their charge or energy together when
// they say it, else their capacities' mean), charging when one is, and
// the source by the mains supplies (online or not), else by the batteries'
// status. A battery whose scope is a device's (a mouse's) is not the host's.
func parsePowerSupplies(fsys fs.FS) (batteryReading, error) {
	dirs, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return batteryReading{}, err
	}
	read := func(dir, name string) string {
		b, err := fs.ReadFile(fsys, dir+"/"+name)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	num := func(dir, name string) (int64, bool) {
		n, err := strconv.ParseInt(read(dir, name), 10, 64)
		return n, err == nil
	}
	var rd batteryReading
	var now, full int64
	var caps, batteries int
	mains, online := false, false
	discharging := false
	for _, d := range dirs {
		dir := d.Name()
		switch read(dir, "type") {
		case "Mains", "USB":
			mains = true
			if read(dir, "online") == "1" {
				online = true
			}
		case "Battery":
			if read(dir, "scope") == "Device" || read(dir, "present") == "0" {
				continue
			}
			batteries++
			rd.present = true
			status := read(dir, "status")
			rd.charging = rd.charging || status == "Charging"
			discharging = discharging || status == "Discharging"
			n, okN := num(dir, "energy_now")
			f, okF := num(dir, "energy_full")
			if !okN || !okF {
				n, okN = num(dir, "charge_now")
				f, okF = num(dir, "charge_full")
			}
			if okN && okF && f > 0 {
				now, full = now+n, full+f
			}
			if c, ok := num(dir, "capacity"); ok {
				caps += int(c)
			}
		}
	}
	switch {
	case full > 0:
		rd.level = int((now*100 + full/2) / full)
	case batteries > 0:
		rd.level = caps / batteries
	}
	rd.level = min(max(rd.level, 0), 100)
	switch {
	case mains && online:
		rd.source = "ac"
	case mains:
		rd.source = "battery"
	case rd.present && discharging:
		rd.source = "battery"
	case rd.present && rd.charging:
		rd.source = "ac"
	}
	return rd, nil
}

// parsePowerStatus reads Windows's SYSTEM_POWER_STATUS: ACLineStatus (0
// off, 1 on, 255 unknown), BatteryFlag (8 charging, 128 no battery, 255
// unknown), BatteryLifePercent (255 unknown).
func parsePowerStatus(b []byte) (batteryReading, error) {
	if len(b) < 12 {
		return batteryReading{}, fmt.Errorf("a power status of %d bytes", len(b))
	}
	line, flag, percent := b[0], b[1], b[2]
	var rd batteryReading
	switch line {
	case 0:
		rd.source = "battery"
	case 1:
		rd.source = "ac"
	}
	rd.present = flag != 255 && flag&128 == 0 && percent != 255
	if rd.present {
		rd.level = min(int(percent), 100)
		rd.charging = flag&8 != 0
	}
	return rd, nil
}
