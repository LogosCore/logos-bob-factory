package main

import (
	"github.com/logoscore/logos-golang-protocol/protocol"
)

// audioInputs lists the inputs the microphone command may record, in the
// host's order (microphone_*.go): each one's input (what its Input param
// takes), its name where the host has another, and what the host says of
// it. Linux: the sound server's sources, as the minion's user; Windows:
// waveIn's devices.
func (r *runner) audioInputs(t *task) {
	ins, err := hostAudioInputs()
	if err != nil {
		r.end(t, false, nil, err.Error())
		return
	}
	r.sendTable(t, "Audio inputs", audioInputColumns, audioInputRows(ins))
}

// audioInput is one of the host's inputs: an empty field is one the host
// does not say.
type audioInput struct {
	// input is how the host shows it, and name its own name (Linux: the
	// source's, as alsa_input.usb-...): the Input param takes either, or a
	// part of either.
	input, name string
	// kind is "capture" (a microphone, a line in) or "monitor" (the sound
	// a sink plays).
	kind      string
	isDefault bool
	state     string
	// muted is nil where the host does not say.
	muted *bool
	// port is its active port (a jack, a microphone of a laptop's), and
	// unplugged whether nothing is plugged in it.
	port      string
	unplugged bool
	bus       string
	channels  int
	rate      int
}

var audioInputColumns = []protocol.TableColumn{
	textCol("input", "Input"), textCol("name", "Name"), textCol("kind", "Kind"),
	{Key: "default", Label: "Default", Type: protocol.FieldBool},
	textCol("state", "State"),
	{Key: "muted", Label: "Muted", Type: protocol.FieldBool},
	textCol("port", "Port"), textCol("bus", "Bus"), intCol("channels", "Channels"),
	{Key: "rate", Label: "Rate", Type: protocol.FieldInt, Unit: "Hz"},
}

// audioInputRows are the inputs as rows, in the host's order.
func audioInputRows(ins []audioInput) [][]any {
	rows := make([][]any, 0, len(ins))
	for _, in := range ins {
		port := in.port
		if port != "" && in.unplugged {
			port += " (unplugged)"
		}
		var muted any
		if in.muted != nil {
			muted = *in.muted
		}
		name := in.name
		if name == in.input {
			name = ""
		}
		rows = append(rows, []any{in.input, orNil(name), orNil(in.kind), in.isDefault, orNil(in.state), muted, orNil(port),
			orNil(in.bus), orNil(int64(in.channels)), orNil(int64(in.rate))})
	}
	return rows
}
