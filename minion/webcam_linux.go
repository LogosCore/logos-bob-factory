//go:build linux

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// The camera through Video4Linux, in plain Go: /dev/video* that capture
// video (a camera's metadata node aside), its Motion-JPEG pictures where it
// gives them (taken as they are, their Huffman tables added: withHuffman),
// else its YUYV ones, made JPEGs here; the rate asked as near as it gives;
// mmap'ed buffers, a picture taken as the kernel says it is there (select).

const (
	v4l2BufTypeCapture = 1
	v4l2MemoryMmap     = 1
	v4l2CapCapture     = 0x00000001
	v4l2CapStreaming   = 0x04000000
	v4l2CapDeviceCaps  = 0x80000000
	// camBuffers is how many pictures the kernel fills ahead.
	camBuffers = 4
	// camWait is how long a Frame waits at a time, before it looks again
	// (a Close), in microseconds.
	camWait = 200_000
)

func fourcc(s string) uint32 {
	return uint32(s[0]) | uint32(s[1])<<8 | uint32(s[2])<<16 | uint32(s[3])<<24
}

var (
	pixMJPEG = fourcc("MJPG")
	pixYUYV  = fourcc("YUYV")
)

type v4l2Capability struct {
	Driver       [16]byte
	Card         [32]byte
	BusInfo      [32]byte
	Version      uint32
	Capabilities uint32
	DeviceCaps   uint32
	Reserved     [3]uint32
}

type v4l2Fmtdesc struct {
	Index       uint32
	Type        uint32
	Flags       uint32
	Description [32]byte
	PixelFormat uint32
	MbusCode    uint32
	Reserved    [3]uint32
}

type v4l2PixFormat struct {
	Width, Height, PixelFormat, Field, BytesPerLine, SizeImage, Colorspace, Priv, Flags, YcbcrEnc, Quantization, XferFunc uint32
}

// v4l2Format: its union is 200 bytes, aligned as a pointer (one of its
// members holds them).
type v4l2Format struct {
	Type uint32
	Fmt  [200 / unsafe.Sizeof(uintptr(0))]uintptr
}

type v4l2Streamparm struct {
	Type uint32
	// Capture: capability, capturemode, timeperframe (numerator,
	// denominator), extendedmode, readbuffers, reserved.
	Parm [50]uint32
}

type v4l2RequestBuffers struct {
	Count, Type, Memory, Capabilities uint32
	Flags                             uint8
	Reserved                          [3]uint8
}

type v4l2Timecode struct {
	Type, Flags                     uint32
	Frames, Seconds, Minutes, Hours uint8
	Userbits                        [4]uint8
}

// v4l2Buffer: its timestamp a struct timeval (C longs), m a union as wide
// as an unsigned long.
type v4l2Buffer struct {
	Index, Type, BytesUsed, Flags, Field uint32
	TimestampSec, TimestampUsec          uintptr
	Timecode                             v4l2Timecode
	Sequence, Memory                     uint32
	M                                    uintptr
	Length, Reserved2                    uint32
	RequestFD                            int32
}

// ioc is an ioctl's number: its direction (1 write, 2 read, 3 both), 'V',
// its number, its argument's size.
func ioc(dir, nr, size uintptr) uintptr { return dir<<30 | size<<16 | 'V'<<8 | nr }

var (
	vidiocQuerycap = ioc(2, 0, unsafe.Sizeof(v4l2Capability{}))
	vidiocEnumFmt  = ioc(3, 2, unsafe.Sizeof(v4l2Fmtdesc{}))
	vidiocSFmt     = ioc(3, 5, unsafe.Sizeof(v4l2Format{}))
	vidiocReqbufs  = ioc(3, 8, unsafe.Sizeof(v4l2RequestBuffers{}))
	vidiocQuerybuf = ioc(3, 9, unsafe.Sizeof(v4l2Buffer{}))
	vidiocQbuf     = ioc(3, 15, unsafe.Sizeof(v4l2Buffer{}))
	vidiocDqbuf    = ioc(3, 17, unsafe.Sizeof(v4l2Buffer{}))
	vidiocStreamon = ioc(1, 18, unsafe.Sizeof(int32(0)))
	vidiocStreamof = ioc(1, 19, unsafe.Sizeof(int32(0)))
	vidiocSParm    = ioc(3, 22, unsafe.Sizeof(v4l2Streamparm{}))
	vidiocEnumSize = ioc(3, 74, unsafe.Sizeof(v4l2Frmsizeenum{}))
	vidiocEnumIval = ioc(3, 75, unsafe.Sizeof(v4l2Frmivalenum{}))
)

// v4l2Frmsizeenum: a size a format gives (type 1, discrete: width,
// height; 2 or 3, continuous or stepwise: min width, max width, step, min
// height, max height, step).
type v4l2Frmsizeenum struct {
	Index, PixelFormat, Type uint32
	U                        [6]uint32
	Reserved                 [2]uint32
}

// v4l2Frmivalenum: an interval a format gives at a size (type 1,
// discrete: numerator, denominator; else the shortest first).
type v4l2Frmivalenum struct {
	Index, PixelFormat, Width, Height, Type uint32
	U                                       [6]uint32
	Reserved                                [2]uint32
}

func v4lIoctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		switch e {
		case 0:
			return nil
		case syscall.EINTR:
			continue
		}
		return e
	}
}

func v4lString(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return strings.TrimSpace(string(b))
}

// v4l2Camera is a /dev/video* that captures video: its path and its card's name.
type v4l2Camera struct{ path, name string }

// v4l2Cameras are the host's cameras, by path; denied, the paths the
// minion's user may not open.
func v4l2Cameras() (cams []v4l2Camera, denied []string) {
	paths, _ := filepath.Glob("/dev/video*")
	sort.Slice(paths, func(i, j int) bool {
		return len(paths[i]) < len(paths[j]) || (len(paths[i]) == len(paths[j]) && paths[i] < paths[j])
	})
	for _, p := range paths {
		fd, err := syscall.Open(p, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
				denied = append(denied, p)
			}
			continue
		}
		var c v4l2Capability
		err = v4lIoctl(fd, vidiocQuerycap, unsafe.Pointer(&c))
		_ = syscall.Close(fd)
		if err != nil {
			continue
		}
		caps := c.Capabilities
		if caps&v4l2CapDeviceCaps != 0 {
			caps = c.DeviceCaps
		}
		if caps&v4l2CapCapture == 0 || caps&v4l2CapStreaming == 0 {
			continue
		}
		cams = append(cams, v4l2Camera{path: p, name: v4lString(c.Card[:])})
	}
	return cams, denied
}

// openHostCam opens the camera device names (its path, or a part of its
// name; none: the first).
func openHostCam(device string, w, h, fps, quality int) (camSource, error) {
	cams, denied := v4l2Cameras()
	if len(cams) == 0 {
		if len(denied) > 0 {
			return nil, fmt.Errorf("the minion's user may not open the host's cameras (%s): it is not in the video group", strings.Join(denied, ", "))
		}
		return nil, errors.New("the host has no camera: no /dev/video* captures video")
	}
	inputs := make([]micInput, len(cams))
	for i, c := range cams {
		inputs[i] = micInput{name: c.path, description: c.name}
	}
	i, err := pickMicInput(inputs, device)
	if err != nil {
		return nil, err
	}
	cam := cams[max(i, 0)]
	return openV4L2(cam, w, h, fps, quality)
}

// v4l2Cam is an open camera, streaming. A Frame holds mu while it runs;
// Close says closed, and releases it once a Frame returns.
type v4l2Cam struct {
	mu      sync.Mutex
	fd      int
	name    string
	w, h    int
	pix     uint32
	quality int
	bufs    [][]byte
	closed  atomic.Bool
}

func openV4L2(cam v4l2Camera, w, h, fps, quality int) (*v4l2Cam, error) {
	fd, err := syscall.Open(cam.path, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cam.path, err)
	}
	c := &v4l2Cam{fd: fd, name: cam.name, quality: quality}
	if c.name == "" {
		c.name = cam.path
	}
	fail := func(what string, err error) (*v4l2Cam, error) {
		c.release()
		return nil, fmt.Errorf("%s (%s): %s: %w", c.name, cam.path, what, err)
	}
	// Its formats: Motion-JPEG first, else YUYV.
	var mjpeg, yuyv bool
	for i := uint32(0); ; i++ {
		d := v4l2Fmtdesc{Index: i, Type: v4l2BufTypeCapture}
		if v4lIoctl(fd, vidiocEnumFmt, unsafe.Pointer(&d)) != nil {
			break
		}
		mjpeg = mjpeg || d.PixelFormat == pixMJPEG
		yuyv = yuyv || d.PixelFormat == pixYUYV
	}
	switch {
	case mjpeg:
		c.pix = pixMJPEG
	case yuyv:
		c.pix = pixYUYV
	default:
		c.release()
		return nil, fmt.Errorf("%s (%s) gives neither Motion-JPEG nor YUYV pictures", c.name, cam.path)
	}
	f := v4l2Format{Type: v4l2BufTypeCapture}
	pix := (*v4l2PixFormat)(unsafe.Pointer(&f.Fmt[0]))
	pix.Width, pix.Height, pix.PixelFormat = uint32(w), uint32(h), c.pix
	if err := v4lIoctl(fd, vidiocSFmt, unsafe.Pointer(&f)); err != nil {
		return fail("its format", err)
	}
	c.w, c.h = int(pix.Width), int(pix.Height)
	// Its rate as near as it gives (it may not: the pictures past the rate are dropped).
	parm := v4l2Streamparm{Type: v4l2BufTypeCapture}
	parm.Parm[2], parm.Parm[3] = 1, uint32(fps)
	_ = v4lIoctl(fd, vidiocSParm, unsafe.Pointer(&parm))
	req := v4l2RequestBuffers{Count: camBuffers, Type: v4l2BufTypeCapture, Memory: v4l2MemoryMmap}
	if err := v4lIoctl(fd, vidiocReqbufs, unsafe.Pointer(&req)); err != nil {
		return fail("its buffers", err)
	}
	if req.Count == 0 {
		return fail("its buffers", errors.New("none given"))
	}
	for i := uint32(0); i < req.Count; i++ {
		b := v4l2Buffer{Index: i, Type: v4l2BufTypeCapture, Memory: v4l2MemoryMmap}
		if err := v4lIoctl(fd, vidiocQuerybuf, unsafe.Pointer(&b)); err != nil {
			return fail("a buffer", err)
		}
		m, err := syscall.Mmap(fd, int64(uint32(b.M)), int(b.Length), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			return fail("mapping a buffer", err)
		}
		c.bufs = append(c.bufs, m)
		if err := v4lIoctl(fd, vidiocQbuf, unsafe.Pointer(&b)); err != nil {
			return fail("queueing a buffer", err)
		}
	}
	typ := int32(v4l2BufTypeCapture)
	if err := v4lIoctl(fd, vidiocStreamon, unsafe.Pointer(&typ)); err != nil {
		if errors.Is(err, syscall.EBUSY) {
			return fail("starting", errors.New("another program uses it"))
		}
		return fail("starting", err)
	}
	return c, nil
}

func (c *v4l2Cam) Name() string     { return c.name }
func (c *v4l2Cam) Size() (int, int) { return c.w, c.h }

func (c *v4l2Cam) Frame() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if c.closed.Load() || c.fd < 0 {
			return nil, io.EOF
		}
		var set syscall.FdSet
		set.Bits[c.fd/(8*int(unsafe.Sizeof(set.Bits[0])))] |= 1 << (uint(c.fd) % (8 * uint(unsafe.Sizeof(set.Bits[0]))))
		tv := syscall.NsecToTimeval((camWait * time.Microsecond).Nanoseconds())
		n, err := syscall.Select(c.fd+1, &set, nil, nil, &tv)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return nil, err
		}
		if n == 0 {
			continue
		}
		b := v4l2Buffer{Type: v4l2BufTypeCapture, Memory: v4l2MemoryMmap}
		if err := v4lIoctl(c.fd, vidiocDqbuf, unsafe.Pointer(&b)); err != nil {
			if errors.Is(err, syscall.EAGAIN) {
				continue
			}
			if errors.Is(err, syscall.ENODEV) {
				return nil, errors.New("it is gone (unplugged)")
			}
			return nil, err
		}
		var pic []byte
		if int(b.Index) < len(c.bufs) && b.BytesUsed > 0 {
			pic = append([]byte(nil), c.bufs[b.Index][:min(int(b.BytesUsed), len(c.bufs[b.Index]))]...)
		}
		if err := v4lIoctl(c.fd, vidiocQbuf, unsafe.Pointer(&b)); err != nil {
			return nil, err
		}
		if len(pic) == 0 {
			continue
		}
		if c.pix == pixMJPEG {
			return withHuffman(pic), nil
		}
		return yuyvJPEG(pic, c.w, c.h, c.quality)
	}
}

func (c *v4l2Cam) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.release()
	return nil
}

// release stops it streaming and lets go of its buffers and its device.
func (c *v4l2Cam) release() {
	if c.fd < 0 {
		return
	}
	typ := int32(v4l2BufTypeCapture)
	_ = v4lIoctl(c.fd, vidiocStreamof, unsafe.Pointer(&typ))
	for _, b := range c.bufs {
		_ = syscall.Munmap(b)
	}
	c.bufs = nil
	_ = syscall.Close(c.fd)
	c.fd = -1
}

// hostVideoInputs are the host's cameras: each one's formats, sizes and
// fastest rate, as Video4Linux says them (the camera not started).
func hostVideoInputs() ([]videoInput, error) {
	cams, denied := v4l2Cameras()
	if len(cams) == 0 && len(denied) > 0 {
		return nil, fmt.Errorf("the minion's user may not open the host's cameras (%s): it is not in the video group", strings.Join(denied, ", "))
	}
	out := make([]videoInput, 0, len(cams))
	for i, c := range cams {
		in := videoInput{name: c.name, path: c.path, isDefault: i == 0}
		if fd, err := syscall.Open(c.path, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0); err == nil {
			describeV4L2(fd, &in)
			_ = syscall.Close(fd)
		}
		out = append(out, in)
	}
	return out, nil
}

// describeV4L2 reads an open camera's bus, formats, sizes and fastest rate.
func describeV4L2(fd int, in *videoInput) {
	var c v4l2Capability
	if v4lIoctl(fd, vidiocQuerycap, unsafe.Pointer(&c)) == nil {
		in.bus = v4lString(c.BusInfo[:])
	}
	for i := uint32(0); ; i++ {
		d := v4l2Fmtdesc{Index: i, Type: v4l2BufTypeCapture}
		if v4lIoctl(fd, vidiocEnumFmt, unsafe.Pointer(&d)) != nil {
			break
		}
		in.formats = append(in.formats, fourccText(d.PixelFormat))
		for j := uint32(0); ; j++ {
			sz := v4l2Frmsizeenum{Index: j, PixelFormat: d.PixelFormat}
			if v4lIoctl(fd, vidiocEnumSize, unsafe.Pointer(&sz)) != nil {
				break
			}
			if sz.Type != 1 {
				// Continuous or stepwise: its least and its greatest.
				in.stepwise = true
				in.sizes = append(in.sizes, [2]int{int(sz.U[0]), int(sz.U[3])}, [2]int{int(sz.U[1]), int(sz.U[4])})
				break
			}
			w, h := sz.U[0], sz.U[1]
			in.sizes = append(in.sizes, [2]int{int(w), int(h)})
			for k := uint32(0); ; k++ {
				iv := v4l2Frmivalenum{Index: k, PixelFormat: d.PixelFormat, Width: w, Height: h}
				if v4lIoctl(fd, vidiocEnumIval, unsafe.Pointer(&iv)) != nil {
					break
				}
				if iv.U[0] != 0 {
					in.fps = max(in.fps, float64(iv.U[1])/float64(iv.U[0]))
				}
				if iv.Type != 1 {
					break
				}
			}
		}
	}
}

// fourccText is a pixel format's four characters, trailing spaces cut.
func fourccText(f uint32) string {
	return strings.TrimSpace(string([]byte{byte(f), byte(f >> 8), byte(f >> 16), byte(f >> 24)}))
}
