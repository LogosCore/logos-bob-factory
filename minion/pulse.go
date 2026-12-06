//go:build linux

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A PulseAudio client of the native protocol, in plain Go, for recording
// alone: PulseAudio's server and PipeWire's (pipewire-pulse) both speak it,
// over a unix socket in the user's runtime directory. A packet is a
// 20-byte header (length, channel, offset, flags: big-endian) and its
// payload; a command's (channel 0xFFFFFFFF) is a tag struct: every value
// after a byte saying its type. A record stream's samples come as packets
// on its channel.

const (
	pulseVersion    = 32
	pulseNoIndex    = 0xFFFFFFFF
	pulseCommand    = 0xFFFFFFFF
	pulseS16LE      = 3
	pulseVolumeNorm = 0x10000

	pulseCmdError              = 0
	pulseCmdReply              = 2
	pulseCmdCreateRecordStream = 5
	pulseCmdAuth               = 8
	pulseCmdSetClientName      = 9
	pulseCmdGetServerInfo      = 20
	pulseCmdGetSourceInfoList  = 24
	pulseCmdRecordStreamKilled = 65

	// pulseMaxPacket bounds a packet the client takes.
	pulseMaxPacket = 16 << 20
)

// pulseErrors are the server's error codes the client says by name.
var pulseErrors = map[uint32]string{1: "access denied", 2: "unknown command", 3: "invalid argument", 4: "entity exists",
	5: "no such entity", 6: "connection refused", 7: "protocol error", 8: "timeout", 9: "no authentication key",
	10: "internal error", 11: "connection terminated", 12: "entity killed", 13: "invalid server", 15: "bad state",
	16: "no data", 17: "incompatible protocol version", 19: "not supported", 25: "busy"}

// pulseTags writes a tag struct.
type pulseTags struct{ b []byte }

func (w *pulseTags) u32(v uint32) { w.b = binary.BigEndian.AppendUint32(append(w.b, 'L'), v) }
func (w *pulseTags) u8(v byte)    { w.b = append(w.b, 'B', v) }
func (w *pulseTags) boolean(v bool) {
	if v {
		w.b = append(w.b, '1')
	} else {
		w.b = append(w.b, '0')
	}
}

func (w *pulseTags) str(s string) {
	if s == "" {
		w.b = append(w.b, 'N')
		return
	}
	w.b = append(append(append(w.b, 't'), s...), 0)
}

func (w *pulseTags) arbitrary(x []byte) {
	w.b = binary.BigEndian.AppendUint32(append(w.b, 'x'), uint32(len(x)))
	w.b = append(w.b, x...)
}

func (w *pulseTags) sampleSpec(format, channels byte, rate uint32) {
	w.b = binary.BigEndian.AppendUint32(append(w.b, 'a', format, channels), rate)
}

func (w *pulseTags) channelMap(positions []byte) {
	w.b = append(append(w.b, 'm', byte(len(positions))), positions...)
}

func (w *pulseTags) volumes(n int, v uint32) {
	w.b = append(w.b, 'v', byte(n))
	for range n {
		w.b = binary.BigEndian.AppendUint32(w.b, v)
	}
}

// props writes a property list of strings.
func (w *pulseTags) props(kv ...string) {
	w.b = append(w.b, 'P')
	for i := 0; i+1 < len(kv); i += 2 {
		w.str(kv[i])
		v := append([]byte(kv[i+1]), 0)
		w.u32(uint32(len(v)))
		w.arbitrary(v)
	}
	w.b = append(w.b, 'N')
}

// pulseValues reads a tag struct as its values, in order: a u32, u8, u64
// and s64 as numbers (uint64 or int64), a string as a string (a null one
// as nil), a bool as a bool, a property list as map[string]string, and
// the rest (a sample spec, a channel map, volumes, times, a format) as
// pulseOther, so a reader counts them.
func pulseValues(b []byte) ([]any, error) {
	var out []any
	r := bytes.NewReader(b)
	for r.Len() > 0 {
		v, err := pulseValue(r)
		if err != nil {
			return out, err
		}
		out = append(out, v)
	}
	return out, nil
}

type pulseOther byte

// pulseSpec is a sample spec: format, channels, rate.
type pulseSpec struct {
	format, channels byte
	rate             uint32
}

var errPulseShort = errors.New("a tag struct cut short")

func pulseValue(r *bytes.Reader) (any, error) {
	tag, err := r.ReadByte()
	if err != nil {
		return nil, errPulseShort
	}
	fixed := func(n int) ([]byte, error) {
		if r.Len() < n {
			return nil, errPulseShort
		}
		b := make([]byte, n)
		_, _ = r.Read(b)
		return b, nil
	}
	switch tag {
	case 'L', 'V':
		b, err := fixed(4)
		if err != nil {
			return nil, err
		}
		return uint64(binary.BigEndian.Uint32(b)), nil
	case 'B':
		b, err := fixed(1)
		if err != nil {
			return nil, err
		}
		return uint64(b[0]), nil
	case 'R', 'U':
		b, err := fixed(8)
		if err != nil {
			return nil, err
		}
		return binary.BigEndian.Uint64(b), nil
	case 'r':
		b, err := fixed(8)
		if err != nil {
			return nil, err
		}
		return int64(binary.BigEndian.Uint64(b)), nil
	case 't':
		var s []byte
		for {
			c, err := r.ReadByte()
			if err != nil {
				return nil, errPulseShort
			}
			if c == 0 {
				return string(s), nil
			}
			s = append(s, c)
		}
	case 'N':
		return nil, nil
	case '1', '0':
		return tag == '1', nil
	case 'x':
		b, err := fixed(4)
		if err != nil {
			return nil, err
		}
		n := binary.BigEndian.Uint32(b)
		if uint64(n) > uint64(r.Len()) {
			return nil, errPulseShort
		}
		return fixed(int(n))
	case 'a':
		b, err := fixed(6)
		if err != nil {
			return nil, err
		}
		return pulseSpec{format: b[0], channels: b[1], rate: binary.BigEndian.Uint32(b[2:])}, nil
	case 'T':
		_, err := fixed(8)
		return pulseOther(tag), err
	case 'm':
		n, err := fixed(1)
		if err != nil {
			return nil, err
		}
		_, err = fixed(int(n[0]))
		return pulseOther(tag), err
	case 'v':
		n, err := fixed(1)
		if err != nil {
			return nil, err
		}
		_, err = fixed(4 * int(n[0]))
		return pulseOther(tag), err
	case 'P':
		props := map[string]string{}
		for {
			k, err := pulseValue(r)
			if err != nil {
				return nil, err
			}
			if k == nil {
				return props, nil
			}
			key, ok := k.(string)
			if !ok {
				return nil, errors.New("a property list's key is not a string")
			}
			if _, err := pulseValue(r); err != nil { // its length
				return nil, err
			}
			v, err := pulseValue(r)
			if err != nil {
				return nil, err
			}
			data, _ := v.([]byte)
			props[key] = string(bytes.TrimRight(data, "\x00"))
		}
	case 'f':
		// A format: its encoding (a u8) and its properties.
		if _, err := pulseValue(r); err != nil {
			return nil, err
		}
		if _, err := pulseValue(r); err != nil {
			return nil, err
		}
		return pulseOther(tag), nil
	}
	return nil, fmt.Errorf("a tag struct's unknown type %q", tag)
}

// pulseConn is a connection to the sound server.
type pulseConn struct {
	c   net.Conn
	tag uint32
	// version is the protocol's, the server's and the client's least.
	version uint32
}

// pulseServers are where the sound server may listen: PULSE_SERVER's, else
// the user's runtime directory's socket, else the system-wide one.
func pulseServers() []string {
	if s := os.Getenv("PULSE_SERVER"); s != "" {
		var out []string
		for _, f := range strings.Fields(s) {
			if strings.HasPrefix(f, "{") {
				if i := strings.IndexByte(f, '}'); i >= 0 {
					f = f[i+1:]
				}
			}
			out = append(out, f)
		}
		return out
	}
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		runtime = "/run/user/" + strconv.Itoa(os.Getuid())
	}
	return []string{filepath.Join(runtime, "pulse", "native"), "/var/run/pulse/native"}
}

// dialPulse connects to the sound server and authenticates: its cookie
// (PULSE_COOKIE's, ~/.config/pulse/cookie, else none: a server that asks
// for none, as PipeWire's, takes any).
func dialPulse() (*pulseConn, error) {
	var conn net.Conn
	var errs []string
	for _, s := range pulseServers() {
		network, addr := "unix", s
		switch {
		case strings.HasPrefix(s, "unix:"):
			addr = s[5:]
		case strings.HasPrefix(s, "tcp:"), strings.HasPrefix(s, "tcp4:"), strings.HasPrefix(s, "tcp6:"):
			network, addr, _ = strings.Cut(s, ":")
			if _, _, err := net.SplitHostPort(addr); err != nil {
				addr = net.JoinHostPort(addr, "4713")
			}
		case !strings.HasPrefix(s, "/"):
			network, addr = "tcp", s
			if _, _, err := net.SplitHostPort(addr); err != nil {
				addr = net.JoinHostPort(addr, "4713")
			}
		}
		c, err := net.DialTimeout(network, addr, 5*time.Second)
		if err == nil {
			conn = c
			break
		}
		errs = append(errs, err.Error())
	}
	if conn == nil {
		return nil, fmt.Errorf("no sound server (PulseAudio or PipeWire) for the minion's user: %s", strings.Join(errs, "; "))
	}
	p := &pulseConn{c: conn, version: pulseVersion}
	cookie := make([]byte, 256)
	path := os.Getenv("PULSE_COOKIE")
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".config", "pulse", "cookie")
		}
	}
	if b, err := os.ReadFile(path); err == nil && len(b) == 256 {
		cookie = b
	}
	var auth pulseTags
	auth.u32(pulseVersion)
	auth.arbitrary(cookie)
	reply, err := p.request(pulseCmdAuth, auth.b)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("the sound server: authenticating: %w", err)
	}
	if len(reply) > 0 {
		if v, ok := reply[0].(uint64); ok {
			p.version = min(p.version, uint32(v)&0xFFFF)
		}
	}
	if p.version < 13 {
		_ = conn.Close()
		return nil, fmt.Errorf("the sound server speaks protocol %d: 13 at least", p.version)
	}
	var name pulseTags
	name.props("application.name", "minion", "application.process.id", strconv.Itoa(os.Getpid()))
	if _, err := p.request(pulseCmdSetClientName, name.b); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("the sound server: %w", err)
	}
	return p, nil
}

// send sends a packet on a channel.
func (p *pulseConn) send(channel uint32, payload []byte) error {
	head := make([]byte, 20, 20+len(payload))
	binary.BigEndian.PutUint32(head[0:], uint32(len(payload)))
	binary.BigEndian.PutUint32(head[4:], channel)
	_, err := p.c.Write(append(head, payload...))
	return err
}

// packet reads the next packet: its channel and payload.
func (p *pulseConn) packet() (uint32, []byte, error) {
	var head [20]byte
	if _, err := io.ReadFull(p.c, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[0:])
	if n > pulseMaxPacket {
		return 0, nil, fmt.Errorf("the sound server sent a packet of %d bytes", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(p.c, payload); err != nil {
		return 0, nil, err
	}
	return binary.BigEndian.Uint32(head[4:]), payload, nil
}

// request sends a command and reads packets until its reply: the reply's
// values, or the server's error.
func (p *pulseConn) request(cmd uint32, args []byte) ([]any, error) {
	p.tag++
	tag := p.tag
	var w pulseTags
	w.u32(cmd)
	w.u32(tag)
	if err := p.c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return nil, err
	}
	defer func() { _ = p.c.SetDeadline(time.Time{}) }()
	if err := p.send(pulseCommand, append(w.b, args...)); err != nil {
		return nil, err
	}
	for {
		channel, payload, err := p.packet()
		if err != nil {
			return nil, err
		}
		if channel != pulseCommand {
			continue
		}
		vals, err := pulseValues(payload)
		if err != nil || len(vals) < 2 {
			return nil, fmt.Errorf("a reply that does not read: %v", err)
		}
		op, _ := vals[0].(uint64)
		got, _ := vals[1].(uint64)
		if uint32(got) != tag {
			continue
		}
		switch op {
		case pulseCmdReply:
			return vals[2:], nil
		case pulseCmdError:
			code := uint64(0)
			if len(vals) > 2 {
				code, _ = vals[2].(uint64)
			}
			if name, ok := pulseErrors[uint32(code)]; ok {
				return nil, errors.New(name)
			}
			return nil, fmt.Errorf("error %d", code)
		}
		return nil, fmt.Errorf("an answer %d to command %d", op, cmd)
	}
}

// pulseSource is a source (an input: a microphone, or a sink's monitor):
// its name and description, its sample spec, whether it is muted; its
// state (running: something records it; idle; suspended) from protocol 15;
// its active port (its description) and whether that is unplugged from 16;
// the bus its device is on (usb, pci, bluetooth) from its properties.
type pulseSource struct {
	name, description string
	monitor           bool
	channels          int
	rate              int
	muted             bool
	state             string
	port              string
	unplugged         bool
	bus               string
}

// pulseStates are a source's states by number.
var pulseStates = map[uint64]string{0: "running", 1: "idle", 2: "suspended"}

// defaultSource is the name of the server's default source ("" when it
// says none).
func (p *pulseConn) defaultSource() (string, error) {
	vals, err := p.request(pulseCmdGetServerInfo, nil)
	if err != nil {
		return "", err
	}
	if len(vals) < 7 {
		return "", errPulseShort
	}
	name, _ := vals[6].(string)
	return name, nil
}

// sources lists the server's sources.
func (p *pulseConn) sources() ([]pulseSource, error) {
	vals, err := p.request(pulseCmdGetSourceInfoList, nil)
	if err != nil {
		return nil, err
	}
	return pulseSourceList(vals, p.version)
}

// pulseSourceList reads a source list's values: each source's index, name,
// description, sample spec, channel map, module, volume, mute, the sink it
// monitors and its name, latency, driver, flags; (13) properties,
// configured latency; (15) base volume, state, volume steps, card; (16)
// ports (each a name, description, priority; (24) availability) and the
// active port's name; (22) formats.
func pulseSourceList(vals []any, version uint32) ([]pulseSource, error) {
	var out []pulseSource
	i := 0
	take := func(n int) ([]any, error) {
		if i+n > len(vals) {
			return nil, errPulseShort
		}
		v := vals[i : i+n]
		i += n
		return v, nil
	}
	for i < len(vals) {
		v, err := take(13)
		if err != nil {
			return nil, err
		}
		src := pulseSource{}
		src.name, _ = v[1].(string)
		src.description, _ = v[2].(string)
		if spec, ok := v[3].(pulseSpec); ok {
			src.channels, src.rate = int(spec.channels), int(spec.rate)
		}
		src.muted, _ = v[7].(bool)
		monitorOf, _ := v[8].(uint64)
		src.monitor = monitorOf != pulseNoIndex
		if version >= 13 {
			v, err := take(2)
			if err != nil {
				return nil, err
			}
			if props, ok := v[0].(map[string]string); ok {
				src.bus = props["device.bus"]
			}
		}
		if version >= 15 {
			v, err := take(4)
			if err != nil {
				return nil, err
			}
			if n, ok := v[1].(uint64); ok {
				src.state = pulseStates[n]
			}
		}
		if version >= 16 {
			n, err := take(1)
			if err != nil {
				return nil, err
			}
			ports, _ := n[0].(uint64)
			each := 3
			if version >= 24 {
				each = 4
			}
			if ports > uint64(len(vals)) {
				return nil, errPulseShort
			}
			v, err := take(int(ports)*each + 1)
			if err != nil {
				return nil, err
			}
			if active, _ := v[len(v)-1].(string); active != "" {
				for k := 0; k+each <= len(v)-1; k += each {
					if name, _ := v[k].(string); name == active {
						src.port, _ = v[k+1].(string)
						// Availability (24): 1 is no, an unplugged jack.
						src.unplugged = each == 4 && v[k+3] == uint64(1)
					}
				}
			}
		}
		if version >= 22 {
			n, err := take(1)
			if err != nil {
				return nil, err
			}
			formats, _ := n[0].(uint64)
			if formats > uint64(len(vals)) {
				return nil, errPulseShort
			}
			if _, err := take(int(formats)); err != nil {
				return nil, err
			}
		}
		out = append(out, src)
	}
	return out, nil
}

// pulseRecord is a record stream: its samples as they come.
type pulseRecord struct {
	p       *pulseConn
	channel uint32
	name    string
	left    []byte
}

// record opens a record stream of 16-bit samples from a source (its name;
// none, the default), at rate and channels, a fragment of frag bytes.
func (p *pulseConn) record(source string, rate, channels, frag int) (*pulseRecord, error) {
	positions := []byte{0} // mono
	if channels == 2 {
		positions = []byte{1, 2} // front left, front right
	}
	var w pulseTags
	w.sampleSpec(pulseS16LE, byte(channels), uint32(rate))
	w.channelMap(positions)
	w.u32(pulseNoIndex)
	w.str(source)
	w.u32(pulseNoIndex) // the buffer's longest: the server's
	w.boolean(false)    // corked
	w.u32(uint32(frag))
	// (12) no remap, no remix, fix format, rate and channels, no move,
	// variable rate.
	for range 7 {
		w.boolean(false)
	}
	// (13) peak detect, adjust latency, properties, direct on input.
	w.boolean(false)
	w.boolean(true)
	w.props("media.name", "Microphone")
	w.u32(pulseNoIndex)
	if p.version >= 14 {
		w.boolean(false) // early requests
	}
	if p.version >= 15 {
		w.boolean(false) // don't inhibit auto suspend
		w.boolean(false) // fail on suspend
	}
	if p.version >= 22 {
		w.u8(0) // formats
		w.volumes(channels, pulseVolumeNorm)
		for range 5 { // muted, volume set, muted set, relative, passthrough
			w.boolean(false)
		}
	}
	vals, err := p.request(pulseCmdCreateRecordStream, w.b)
	if err != nil {
		return nil, err
	}
	if len(vals) < 1 {
		return nil, errors.New("a record stream's reply with no channel")
	}
	ch, _ := vals[0].(uint64)
	rec := &pulseRecord{p: p, channel: uint32(ch), name: source}
	// (12) the source's index and name, after the buffer's and the spec.
	if len(vals) >= 8 {
		if name, ok := vals[7].(string); ok && rec.name == "" {
			rec.name = name
		}
	}
	return rec, nil
}

// Read gives the stream's samples as they come.
func (r *pulseRecord) Read(b []byte) (int, error) {
	for len(r.left) == 0 {
		channel, payload, err := r.p.packet()
		if err != nil {
			return 0, err
		}
		if channel == r.channel {
			r.left = payload
			continue
		}
		if channel != pulseCommand {
			continue
		}
		if vals, err := pulseValues(payload); err == nil && len(vals) > 0 {
			if op, _ := vals[0].(uint64); op == pulseCmdRecordStreamKilled {
				return 0, errors.New("the sound server ended the stream (the input went away)")
			}
		}
	}
	n := copy(b, r.left)
	r.left = r.left[n:]
	return n, nil
}

func (r *pulseRecord) Close() error { return r.p.c.Close() }
