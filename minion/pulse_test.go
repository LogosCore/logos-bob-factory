//go:build linux

package main

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakePulse is a sound server of one connection: it answers auth, the
// client's name, the server's info, the sources (written as protocol 32's)
// and a record stream, then sends the stream's samples, a packet the client ignores,
// and the stream's end.
func fakePulse(t *testing.T, samples ...[]byte) <-chan error {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "native")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	t.Setenv("PULSE_SERVER", "unix:"+sock)
	t.Setenv("PULSE_COOKIE", filepath.Join(t.TempDir(), "none"))
	done := make(chan error, 1)
	go func() { done <- servePulse(l, samples) }()
	return done
}

func servePulse(l net.Listener, samples [][]byte) error {
	c, err := l.Accept()
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	p := &pulseConn{c: c}
	reply := func(tag uint64, w pulseTags) error {
		var head pulseTags
		head.u32(pulseCmdReply)
		head.u32(uint32(tag))
		return p.send(pulseCommand, append(head.b, w.b...))
	}
	for {
		ch, payload, err := p.packet()
		if err != nil {
			return err
		}
		vals, err := pulseValues(payload)
		if err != nil || ch != pulseCommand || len(vals) < 2 {
			return errors.New("a command that does not read")
		}
		op, tag, args := vals[0].(uint64), vals[1].(uint64), vals[2:]
		var w pulseTags
		switch op {
		case pulseCmdAuth:
			if args[0] != uint64(pulseVersion) || len(args[1].([]byte)) != 256 {
				return errors.New("auth: " + strings.TrimSpace(string(payload)))
			}
			w.u32(35)
		case pulseCmdSetClientName:
			if args[0].(map[string]string)["application.name"] != "minion" {
				return errors.New("no client name")
			}
			w.u32(5)
		case pulseCmdGetServerInfo:
			for _, v := range []string{"user", "host", "15.0.0", "PulseAudio (on PipeWire 1.2.7)"} {
				w.str(v)
			}
			w.sampleSpec(pulseS16LE, 2, 48000)
			w.str("alsa_output.speaker")
			w.str("alsa_input.usb-Yeti")
			w.u32(1)
			w.channelMap([]byte{1, 2})
		case pulseCmdGetSourceInfoList:
			source := func(index uint32, name, desc string, monitorOf uint32, ports int, bus string, muted bool, state uint32) {
				w.u32(index)
				w.str(name)
				w.str(desc)
				w.sampleSpec(pulseS16LE, 2, 48000)
				w.channelMap([]byte{1, 2})
				w.u32(1)                                       // module
				w.volumes(2, pulseVolumeNorm)                  // volume
				w.boolean(muted)                               // mute
				w.u32(monitorOf)                               // monitor of sink
				w.str("")                                      // its name
				w.b = append(w.b, 'U', 0, 0, 0, 0, 0, 0, 0, 9) // latency
				w.str("driver.c")
				w.u32(0)                                            // flags
				w.props("device.class", "sound", "device.bus", bus) // (13)
				w.b = append(w.b, 'U', 0, 0, 0, 0, 0, 0, 0, 9)
				w.b = binary.BigEndian.AppendUint32(append(w.b, 'V'), pulseVolumeNorm) // (15)
				w.u32(state)
				w.u32(65537)
				w.u32(2)
				w.u32(uint32(ports)) // (16)
				for k := range ports {
					w.str("port" + string(rune('a'+k)))
					w.str("Port " + string(rune('a'+k)))
					w.u32(100)
					w.u32(uint32(k + 1)) // (24): a's unplugged (1), b's plugged in (2)
				}
				w.str("porta")
				w.u8(1) // (22): one format
				w.b = append(w.b, 'f')
				w.u8(1)
				w.props()
			}
			source(0, "alsa_output.speaker.monitor", "Monitor of Speaker", 0, 0, "pci", true, 2)
			source(3, "alsa_input.usb-Yeti", "Yeti Stereo Microphone", pulseNoIndex, 2, "usb", false, 0)
		case pulseCmdCreateRecordStream:
			if args[3] != "alsa_input.usb-Yeti" || args[5] != false || args[6] != uint64(1600) || len(args) != 28 {
				return errors.New("a record stream not asked as it should be")
			}
			w.u32(7)
			w.u32(42)
			w.u32(1 << 20)
			w.u32(1600)
			w.sampleSpec(pulseS16LE, 1, 16000)
			w.channelMap([]byte{0})
			w.u32(3)
			w.str("alsa_input.usb-Yeti")
			w.boolean(false)
		default:
			return errors.New("an unknown command")
		}
		if err := reply(tag, w); err != nil {
			return err
		}
		if op != pulseCmdCreateRecordStream {
			continue
		}
		for i, s := range samples {
			if err := p.send(7, s); err != nil {
				return err
			}
			if i == 0 {
				var started pulseTags
				started.u32(86)
				started.u32(pulseNoIndex)
				started.u32(7)
				if err := p.send(pulseCommand, started.b); err != nil {
					return err
				}
			}
		}
		var killed pulseTags
		killed.u32(pulseCmdRecordStreamKilled)
		killed.u32(pulseNoIndex)
		killed.u32(7)
		if err := p.send(pulseCommand, killed.b); err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, c)
		return nil
	}
}

// The client of the sound server: authenticated, named, the input picked by
// a part of its name (its description its label), a record stream asked for
// at the rate and frame asked, its samples read as they come until the
// server ends it.
func TestPulseMic(t *testing.T) {
	done := fakePulse(t, make([]byte, 1000), make([]byte, 2200))
	m, err := openHostMic("yeti", 16000, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	if m.Name() != "Yeti Stereo Microphone" {
		t.Fatalf("name %q", m.Name())
	}
	n, err := io.ReadFull(m, make([]byte, 3200))
	if err != nil || n != 3200 {
		t.Fatalf("%d bytes: %v", n, err)
	}
	if _, err := m.Read(make([]byte, 10)); err == nil || !strings.Contains(err.Error(), "ended the stream") {
		t.Fatalf("after the stream: %v", err)
	}
	_ = m.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A device that matches no input names them; no server says so.
func TestPulseMicFails(t *testing.T) {
	fakePulse(t)
	if _, err := openHostMic("webcam", 16000, 1); err == nil || !strings.Contains(err.Error(), `"Yeti Stereo Microphone" (alsa_input.usb-Yeti)`) {
		t.Fatalf("no such input: %v", err)
	}
	t.Setenv("PULSE_SERVER", "unix:"+filepath.Join(t.TempDir(), "none"))
	if _, err := openHostMic("", 16000, 1); err == nil || !strings.HasPrefix(err.Error(), "no sound server (PulseAudio or PipeWire) for the minion's user: ") {
		t.Fatalf("no server: %v", err)
	}
	if _, err := pulseValues([]byte{'L', 0, 0}); err == nil {
		t.Fatal("a short u32 reads")
	}
	if _, err := pulseValues([]byte{'?'}); err == nil {
		t.Fatal("an unknown type reads")
	}
}

// The sources as the audio inputs table lists them: the default marked, a
// monitor's kind, the state, the mute, the active port (unplugged), the bus,
// the sample spec.
func TestPulseInputs(t *testing.T) {
	done := fakePulse(t)
	ins, err := hostAudioInputs()
	if err != nil {
		t.Fatal(err)
	}
	got := audioInputRows(ins)
	want := [][]any{
		{"Monitor of Speaker", "alsa_output.speaker.monitor", "monitor", false, "suspended", true, nil, "pci", int64(2), int64(48000)},
		{"Yeti Stereo Microphone", "alsa_input.usb-Yeti", "capture", true, "running", false, "Port a (unplugged)", "usb", int64(2), int64(48000)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows\n%#v\nwant\n%#v", got, want)
	}
	if err := <-done; err == nil || !errors.Is(err, io.EOF) {
		t.Fatalf("the server: %v", err)
	}
	t.Setenv("PULSE_SERVER", "unix:"+filepath.Join(t.TempDir(), "none"))
	if _, err := hostAudioInputs(); err == nil || !strings.HasPrefix(err.Error(), "no sound server") {
		t.Fatalf("no server: %v", err)
	}
}
