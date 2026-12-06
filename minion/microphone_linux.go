package main

import (
	"errors"
	"fmt"
)

// openHostMic opens a source of the sound server (pulse.go): the one device
// names, else the server's default; Name is its description.
func openHostMic(device string, rate, channels int) (micSource, error) {
	p, err := dialPulse()
	if err != nil {
		return nil, err
	}
	sources, err := p.sources()
	if err != nil {
		_ = p.c.Close()
		return nil, fmt.Errorf("the sound server's inputs: %w", err)
	}
	if len(sources) == 0 {
		_ = p.c.Close()
		return nil, errors.New("the sound server has no input")
	}
	inputs := make([]micInput, len(sources))
	for i, s := range sources {
		inputs[i] = micInput{name: s.name, description: s.description}
	}
	i, err := pickMicInput(inputs, device)
	if err != nil {
		_ = p.c.Close()
		return nil, err
	}
	name := ""
	if i >= 0 {
		name = sources[i].name
	}
	rec, err := p.record(name, rate, channels, rate*channels*2*micFrameMs/1000)
	if err != nil {
		_ = p.c.Close()
		return nil, fmt.Errorf("the sound server: recording: %w", err)
	}
	return &pulseMic{pulseRecord: rec, label: describeSource(sources, rec.name)}, nil
}

type pulseMic struct {
	*pulseRecord
	label string
}

func (m *pulseMic) Name() string { return m.label }

// describeSource is a source's description, by its name (else the name).
func describeSource(sources []pulseSource, name string) string {
	for _, s := range sources {
		if s.name == name && s.description != "" {
			return s.description
		}
	}
	return name
}

// hostAudioInputs are the sound server's sources, the default marked.
func hostAudioInputs() ([]audioInput, error) {
	p, err := dialPulse()
	if err != nil {
		return nil, err
	}
	defer func() { _ = p.c.Close() }()
	sources, err := p.sources()
	if err != nil {
		return nil, fmt.Errorf("the sound server's inputs: %w", err)
	}
	def, _ := p.defaultSource()
	out := make([]audioInput, 0, len(sources))
	for _, s := range sources {
		in := audioInput{input: s.description, name: s.name, kind: "capture", isDefault: s.name == def, state: s.state,
			muted: &s.muted, port: s.port, unplugged: s.unplugged, bus: s.bus, channels: s.channels, rate: s.rate}
		if s.monitor {
			in.kind = "monitor"
		}
		if in.input == "" {
			in.input = s.name
		}
		out = append(out, in)
	}
	return out, nil
}
