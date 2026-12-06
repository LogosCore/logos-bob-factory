//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// The microphone through waveIn (winmm): the input device names, else the
// wave mapper (the host's default input, converting to the rate asked).
// The driver fills micWaveBuffers buffers of a frame each in turn, an event
// set as each is done; they live outside Go's heap (VirtualAlloc), as the
// driver writes them while no call holds them.

var (
	winmm                     = syscall.NewLazyDLL("winmm.dll")
	procWaveInGetNumDevs      = winmm.NewProc("waveInGetNumDevs")
	procWaveInGetDevCapsW     = winmm.NewProc("waveInGetDevCapsW")
	procWaveInGetErrorTextW   = winmm.NewProc("waveInGetErrorTextW")
	procWaveInOpen            = winmm.NewProc("waveInOpen")
	procWaveInPrepareHeader   = winmm.NewProc("waveInPrepareHeader")
	procWaveInUnprepareHeader = winmm.NewProc("waveInUnprepareHeader")
	procWaveInAddBuffer       = winmm.NewProc("waveInAddBuffer")
	procWaveInStart           = winmm.NewProc("waveInStart")
	procWaveInReset           = winmm.NewProc("waveInReset")
	procWaveInClose           = winmm.NewProc("waveInClose")
	procWaveInMessage         = winmm.NewProc("waveInMessage")
	procCreateEventW          = kernel32.NewProc("CreateEventW")
	procSetEvent              = kernel32.NewProc("SetEvent")
	procVirtualAlloc          = kernel32.NewProc("VirtualAlloc")
	procVirtualFree           = kernel32.NewProc("VirtualFree")
)

const (
	waveMapper    = 0xFFFFFFFF
	callbackEvent = 0x00050000
	whdrDone      = 0x1
	waveFormatPCM = 1
	memCommit     = 0x1000
	memReserve    = 0x2000
	memRelease    = 0x8000
	pageReadWrite = 0x04
	// drvmMapperPreferredGet asks the wave mapper for its device: the
	// host's default input.
	drvmMapperPreferredGet = 0x2015
	micWaveBuffers         = 8
	// micWaveWait is how long a Read waits for the event at a time, in
	// milliseconds, before it looks again (a Close).
	micWaveWait = 200
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	Size           uint16
}

type waveHdr struct {
	Data          uintptr
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	Loops         uint32
	Next          uintptr
	Reserved      uintptr
}

type waveInCaps struct {
	Mid           uint16
	Pid           uint16
	DriverVersion uint32
	Pname         [32]uint16
	Formats       uint32
	Channels      uint16
	Reserved      uint16
}

// waveErr is an MMRESULT as winmm says it.
func waveErr(call string, mmr uintptr) error {
	var text [256]uint16
	if r, _, _ := procWaveInGetErrorTextW.Call(mmr, uintptr(unsafe.Pointer(&text[0])), uintptr(len(text))); r == 0 {
		return fmt.Errorf("%s: %s", call, syscall.UTF16ToString(text[:]))
	}
	return fmt.Errorf("%s: error %d", call, mmr)
}

// waveInputs are the host's inputs, by device id.
func waveInputs() []micInput {
	devs := waveDevices()
	out := make([]micInput, len(devs))
	for i, d := range devs {
		out[i] = micInput{name: d.input}
	}
	return out
}

// waveDevices are the host's inputs, by device id: each one's name (cut to
// 31 characters by waveIn), its channels, and whether the wave mapper picks
// it (the default input).
func waveDevices() []audioInput {
	n, _, _ := procWaveInGetNumDevs.Call()
	preferred, flags := uint32(waveMapper), uint32(0)
	if r, _, _ := procWaveInMessage.Call(waveMapper, drvmMapperPreferredGet, uintptr(unsafe.Pointer(&preferred)),
		uintptr(unsafe.Pointer(&flags))); r != 0 {
		preferred = waveMapper
	}
	var out []audioInput
	for id := uintptr(0); id < n; id++ {
		var caps waveInCaps
		in := audioInput{input: fmt.Sprintf("input %d", id), isDefault: uint32(id) == preferred}
		if r, _, _ := procWaveInGetDevCapsW.Call(id, uintptr(unsafe.Pointer(&caps)), unsafe.Sizeof(caps)); r == 0 {
			in.input, in.channels = syscall.UTF16ToString(caps.Pname[:]), int(caps.Channels)
		}
		out = append(out, in)
	}
	return out
}

// hostAudioInputs are waveIn's devices.
func hostAudioInputs() ([]audioInput, error) {
	return waveDevices(), nil
}

// openHostMic opens the input device names (none: the wave mapper's).
func openHostMic(device string, rate, channels int) (micSource, error) {
	inputs := waveInputs()
	if len(inputs) == 0 {
		return nil, errors.New("the host has no microphone: waveIn finds no input")
	}
	i, err := pickMicInput(inputs, device)
	if err != nil {
		return nil, err
	}
	id, label := uintptr(waveMapper), "Microphone"
	if i >= 0 {
		id, label = uintptr(i), inputs[i].name
	} else if len(inputs) == 1 {
		label = inputs[0].name
	}
	frame := rate * channels * 2 * micFrameMs / 1000
	format := waveFormatEx{FormatTag: waveFormatPCM, Channels: uint16(channels), SamplesPerSec: uint32(rate),
		AvgBytesPerSec: uint32(rate * channels * 2), BlockAlign: uint16(channels * 2), BitsPerSample: 16}
	ev, _, err := procCreateEventW.Call(0, 0, 0, 0)
	if ev == 0 {
		return nil, fmt.Errorf("CreateEventW: %w", err)
	}
	m := &waveMic{event: syscall.Handle(ev), label: label}
	if r, _, _ := procWaveInOpen.Call(uintptr(unsafe.Pointer(&m.wave)), id, uintptr(unsafe.Pointer(&format)), ev, 0, callbackEvent); r != 0 {
		_ = syscall.CloseHandle(m.event)
		return nil, waveErr("waveInOpen", r)
	}
	// The headers, then the buffers, in one block.
	hdrSize := unsafe.Sizeof(waveHdr{})
	size := micWaveBuffers * (hdrSize + uintptr(frame))
	mem, _, err := procVirtualAlloc.Call(0, size, memCommit|memReserve, pageReadWrite)
	if mem == 0 {
		m.release()
		return nil, fmt.Errorf("VirtualAlloc: %w", err)
	}
	m.mem = mem
	block := *(*unsafe.Pointer)(unsafe.Pointer(&mem))
	for k := range micWaveBuffers {
		h := (*waveHdr)(unsafe.Add(block, uintptr(k)*hdrSize))
		buf := unsafe.Add(block, micWaveBuffers*hdrSize+uintptr(k*frame))
		h.Data = uintptr(buf)
		h.BufferLength = uint32(frame)
		m.hdrs = append(m.hdrs, h)
		m.bufs = append(m.bufs, unsafe.Slice((*byte)(buf), frame))
		if r, _, _ := procWaveInPrepareHeader.Call(m.wave, uintptr(unsafe.Pointer(h)), hdrSize); r != 0 {
			m.release()
			return nil, waveErr("waveInPrepareHeader", r)
		}
		m.prepared++
		if r, _, _ := procWaveInAddBuffer.Call(m.wave, uintptr(unsafe.Pointer(h)), hdrSize); r != 0 {
			m.release()
			return nil, waveErr("waveInAddBuffer", r)
		}
	}
	if r, _, _ := procWaveInStart.Call(m.wave); r != 0 {
		m.release()
		return nil, waveErr("waveInStart", r)
	}
	return m, nil
}

// waveMic is an open waveIn device. A Read holds mu while it runs; Close
// says closed, wakes it, and releases the device once it returns.
type waveMic struct {
	mu       sync.Mutex
	wave     uintptr
	event    syscall.Handle
	mem      uintptr
	hdrs     []*waveHdr
	bufs     [][]byte
	prepared int
	next     int
	left     []byte
	label    string
	closed   atomic.Bool
}

func (m *waveMic) Name() string { return m.label }

func (m *waveMic) Read(b []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for len(m.left) == 0 {
		if m.closed.Load() || m.wave == 0 {
			return 0, io.EOF
		}
		h := m.hdrs[m.next]
		if atomic.LoadUint32(&h.Flags)&whdrDone == 0 {
			if _, err := syscall.WaitForSingleObject(m.event, micWaveWait); err != nil {
				return 0, fmt.Errorf("waiting for the microphone: %w", err)
			}
			continue
		}
		n := int(atomic.LoadUint32(&h.BytesRecorded))
		m.left = append([]byte(nil), m.bufs[m.next][:min(n, len(m.bufs[m.next]))]...)
		h.BytesRecorded = 0
		if r, _, _ := procWaveInAddBuffer.Call(m.wave, uintptr(unsafe.Pointer(h)), unsafe.Sizeof(*h)); r != 0 {
			return 0, waveErr("waveInAddBuffer", r)
		}
		m.next = (m.next + 1) % len(m.hdrs)
	}
	n := copy(b, m.left)
	m.left = m.left[n:]
	return n, nil
}

func (m *waveMic) Close() error {
	if m.closed.Swap(true) {
		return nil
	}
	_, _, _ = procSetEvent.Call(uintptr(m.event))
	m.mu.Lock()
	defer m.mu.Unlock()
	m.release()
	return nil
}

// release stops the device and frees what it held: its buffers back from
// the driver (reset), unprepared, then the device, the block, the event.
func (m *waveMic) release() {
	if m.wave != 0 {
		_, _, _ = procWaveInReset.Call(m.wave)
		for _, h := range m.hdrs[:m.prepared] {
			_, _, _ = procWaveInUnprepareHeader.Call(m.wave, uintptr(unsafe.Pointer(h)), unsafe.Sizeof(*h))
		}
		_, _, _ = procWaveInClose.Call(m.wave)
		m.wave = 0
	}
	if m.mem != 0 {
		_, _, _ = procVirtualFree.Call(m.mem, 0, memRelease)
		m.mem = 0
	}
	m.hdrs, m.bufs = nil, nil
	if m.event != 0 {
		_ = syscall.CloseHandle(m.event)
		m.event = 0
	}
}
