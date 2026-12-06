package main

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"testing"
	"testing/fstest"
	"time"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

// sequenced is an event sequence task's parts read as core reads them: each
// named and checked, every event against its type.
func sequenced(t *testing.T, task *task) (protocol.EventSequence, [][]any) {
	t.Helper()
	var head protocol.EventSequence
	types := map[string]protocol.EventType{}
	var events [][]any
	for i, chunk := range task.chunks {
		named, err := protocol.NamedResultData(protocol.ResultEventSequence, chunk)
		if err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
		p, err := protocol.ReadEventSequence(uint64(i), named)
		if err != nil {
			t.Fatalf("part %d does not fit event_sequence: %v", i, err)
		}
		if i == 0 {
			head = *p
		}
		for _, ty := range p.Types {
			types[ty.Key] = ty
		}
		for j, e := range p.Events {
			_, typ, cells, err := protocol.ReadEvent(e)
			if err != nil {
				t.Fatalf("part %d, event %d: %v", i, j, err)
			}
			ty, ok := types[typ]
			if !ok {
				t.Fatalf("part %d, event %d: type %q before it came", i, j, typ)
			}
			if err := ty.CheckCells(cells); err != nil {
				t.Fatalf("part %d, event %d: %v", i, j, err)
			}
		}
		events = append(events, p.Events...)
	}
	return head, events
}

// The level's events as it reaches another step, a whole step from the
// last one said, falling or rising; the source's as it changes; both at the
// first reading.
func TestBatteryWatch(t *testing.T) {
	w := batteryWatch{step: 10}
	at := time.UnixMilli(1000)
	say := func(level int, charging bool, source string) string {
		var out string
		for _, e := range w.events(batteryReading{present: true, level: level, charging: charging, source: source}, at) {
			out += fmt.Sprint(e[1:]) + " "
		}
		return out
	}
	steps := []struct {
		level    int
		charging bool
		source   string
		want     string
	}{
		{83, false, "battery", "[battery_level 83 false] [power battery] "},
		{80, false, "battery", ""},
		{71, false, "battery", ""},
		{70, false, "battery", "[battery_level 70 false] "},
		{69, false, "battery", ""},
		{70, false, "battery", ""},
		{61, false, "battery", ""},
		{58, false, "battery", "[battery_level 58 false] "}, // a step skipped between readings: said at once
		{59, true, "ac", "[power ac] "},
		{65, true, "ac", ""},
		{70, true, "ac", "[battery_level 70 true] "},
		{100, false, "ac", "[battery_level 100 false] "},
		{91, false, "battery", "[power battery] "},
		{90, false, "battery", "[battery_level 90 false] "},
		{90, false, "", ""}, // the source unknown: not a change
	}
	for i, s := range steps {
		if got := say(s.level, s.charging, s.source); got != s.want {
			t.Fatalf("reading %d (%d%%): %q, want %q", i, s.level, got, s.want)
		}
	}
	if e := w.events(batteryReading{present: true, level: 50, source: "battery"}, at); e[0][0] != uint64(1000) {
		t.Fatalf("an event's time: %v", e[0][0])
	}
}

// Linux's power supplies: a laptop's, two batteries, a device's battery,
// and no mains supply at all.
func TestParsePowerSupplies(t *testing.T) {
	for name, c := range map[string]struct {
		fs   fstest.MapFS
		want batteryReading
	}{
		"a laptop on AC, full": {fstest.MapFS{
			"AC/type": {Data: []byte("Mains\n")}, "AC/online": {Data: []byte("1\n")},
			"BAT0/type": {Data: []byte("Battery\n")}, "BAT0/present": {Data: []byte("1\n")}, "BAT0/status": {Data: []byte("Full\n")},
			"BAT0/capacity": {Data: []byte("100\n")}, "BAT0/charge_now": {Data: []byte("4804000\n")}, "BAT0/charge_full": {Data: []byte("4804000\n")},
		}, batteryReading{present: true, level: 100, source: "ac"}},
		"two batteries, charging": {fstest.MapFS{
			"ADP1/type": {Data: []byte("Mains")}, "ADP1/online": {Data: []byte("1")},
			"BAT0/type": {Data: []byte("Battery")}, "BAT0/status": {Data: []byte("Charging")},
			"BAT0/energy_now": {Data: []byte("20000000")}, "BAT0/energy_full": {Data: []byte("40000000")},
			"BAT1/type": {Data: []byte("Battery")}, "BAT1/status": {Data: []byte("Not charging")},
			"BAT1/energy_now": {Data: []byte("10000000")}, "BAT1/energy_full": {Data: []byte("20000000")},
			// A mouse's battery is not the host's.
			"hidpp_battery_0/type": {Data: []byte("Battery")}, "hidpp_battery_0/scope": {Data: []byte("Device")},
			"hidpp_battery_0/capacity": {Data: []byte("5")},
		}, batteryReading{present: true, level: 50, charging: true, source: "ac"}},
		"unplugged": {fstest.MapFS{
			"AC/type": {Data: []byte("Mains")}, "AC/online": {Data: []byte("0")},
			"BAT0/type": {Data: []byte("Battery")}, "BAT0/status": {Data: []byte("Discharging")}, "BAT0/capacity": {Data: []byte("57")},
		}, batteryReading{present: true, level: 57, source: "battery"}},
		"no mains supply, discharging": {fstest.MapFS{
			"BAT0/type": {Data: []byte("Battery")}, "BAT0/status": {Data: []byte("Discharging")}, "BAT0/capacity": {Data: []byte("40")},
		}, batteryReading{present: true, level: 40, source: "battery"}},
		"a battery taken out": {fstest.MapFS{
			"AC/type": {Data: []byte("Mains")}, "AC/online": {Data: []byte("1")},
			"BAT0/type": {Data: []byte("Battery")}, "BAT0/present": {Data: []byte("0")},
		}, batteryReading{source: "ac"}},
		"a server": {fstest.MapFS{}, batteryReading{}},
	} {
		got, err := parsePowerSupplies(c.fs)
		if err != nil || got != c.want {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, c.want)
		}
	}
}

// Windows's SYSTEM_POWER_STATUS.
func TestParsePowerStatus(t *testing.T) {
	status := func(line, flag, percent byte) []byte {
		b := make([]byte, 12)
		b[0], b[1], b[2] = line, flag, percent
		binary.LittleEndian.PutUint32(b[4:], 3600)
		return b
	}
	for name, c := range map[string]struct {
		b    []byte
		want batteryReading
	}{
		"on AC, charging":   {status(1, 8|1, 64), batteryReading{present: true, level: 64, charging: true, source: "ac"}},
		"on battery, low":   {status(0, 2, 30), batteryReading{present: true, level: 30, source: "battery"}},
		"no battery":        {status(1, 128, 255), batteryReading{source: "ac"}},
		"status unknown":    {status(255, 255, 255), batteryReading{}},
		"a percent past it": {status(1, 0, 101), batteryReading{present: true, level: 100, source: "ac"}},
	} {
		got, err := parsePowerStatus(c.b)
		if err != nil || got != c.want {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, c.want)
		}
	}
	if _, err := parsePowerStatus(make([]byte, 4)); err == nil {
		t.Fatal("a short status read")
	}
}

// The monitor on this host: its first part says the title, the types and
// the battery's level and source; it ends when its time is up, or when it
// is cancelled. A host with no battery ends it at once.
func TestBatteryOp(t *testing.T) {
	rd, err := readBattery()
	if err != nil {
		t.Skipf("%s: %v", runtime.GOOS, err)
	}
	args := protocol.Args{batteryInterval: uint64(1000), batteryFor: uint64(1500)}
	_, task := runOp(t, opBattery, args)
	if !rd.present {
		if task.ok || task.err != "no battery on this host" {
			t.Fatalf("no battery: ok %v, %q", task.ok, task.err)
		}
		t.Skip("no battery on this host")
	}
	if !task.ok {
		t.Fatalf("the task failed: %s", task.err)
	}
	head, events := sequenced(t, task)
	if head.Title != "Battery" || len(head.Types) != 2 || len(events) < 1 || events[0][1] != "battery_level" {
		t.Fatalf("head %+v, events %v", head, events)
	}
	t.Logf("this host: %+v, events %v", rd, events)

	// Cancelled: it ends ok, at once (Stop is how a monitor ends).
	r := newRunner(description{Ops: []uint64{opBattery}}, &schedule{interval: time.Second})
	r.start(protocol.TaskItem{T: protocol.ItemTask, Task: make([]byte, 16), Cmd: opBattery})
	time.Sleep(200 * time.Millisecond)
	r.mu.Lock()
	r.tasks[0].cancel()
	r.mu.Unlock()
	if task := waitEnd(t, r, 3*time.Second); !task.ok || task.err != "" {
		t.Fatalf("cancelled: ok %v, %q", task.ok, task.err)
	}
}
