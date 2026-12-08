//go:build windows

package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// The camera through Media Foundation, in plain Go (its COM interfaces
// called by their vtables): the video capture devices, a source reader on
// the one asked; its own Motion-JPEG at the size nearest the one asked
// where it gives it (taken as they are, their Huffman tables added), else
// YUY2 at that size (the reader converting what the camera gives), made
// JPEGs here. ReadSample waits for each picture; Close flushes the reader,
// which ends a ReadSample waiting (shutting the source down alone does not:
// on Windows 11 it waited on), then shuts the source down.

var (
	ole32                                   = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx                      = ole32.NewProc("CoInitializeEx")
	procCoTaskMemFree                       = ole32.NewProc("CoTaskMemFree")
	mfplat                                  = syscall.NewLazyDLL("mfplat.dll")
	procMFStartup                           = mfplat.NewProc("MFStartup")
	procMFCreateAttributes                  = mfplat.NewProc("MFCreateAttributes")
	procMFCreateMediaType                   = mfplat.NewProc("MFCreateMediaType")
	mfdll                                   = syscall.NewLazyDLL("mf.dll")
	procMFEnumDeviceSources                 = mfdll.NewProc("MFEnumDeviceSources")
	mfreadwrite                             = syscall.NewLazyDLL("mfreadwrite.dll")
	procMFCreateSourceReaderFromMediaSource = mfreadwrite.NewProc("MFCreateSourceReaderFromMediaSource")
)

type comGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// guidOf reads "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx".
func guidOf(s string) *comGUID {
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(b) != 16 {
		panic("bad GUID " + s)
	}
	g := &comGUID{Data1: uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]),
		Data2: uint16(b[4])<<8 | uint16(b[5]), Data3: uint16(b[6])<<8 | uint16(b[7])}
	copy(g.Data4[:], b[8:])
	return g
}

// A video format's GUID: its FOURCC, then the base's.
func videoFormat(fourcc string) *comGUID {
	return guidOf(fmt.Sprintf("%08x-0000-0010-8000-00aa00389b71", uint32(fourcc[0])|uint32(fourcc[1])<<8|uint32(fourcc[2])<<16|uint32(fourcc[3])<<24))
}

var (
	mfDevsourceSourceType   = guidOf("c60ac5fe-252a-478f-a0ef-bc8fa5f7cad3")
	mfDevsourceVidcap       = guidOf("8ac3587a-4ae7-42d8-99e0-0a6013eef90f")
	mfDevsourceFriendlyName = guidOf("60d0e559-52f8-4fa2-bbce-acdb34a8ec01")
	mfMtMajorType           = guidOf("48eba18e-f8c9-4687-bf11-0a74c9f96a8f")
	mfMtSubtype             = guidOf("f7e34c9a-42e8-4714-b74b-cb29d72c35e5")
	mfMtFrameSize           = guidOf("1652c33d-d6b2-4012-b834-72030849a37d")
	mfMtFrameRate           = guidOf("c459a2e8-3d2c-4e44-b132-fee5156c7bb0")
	mfMediaTypeVideo        = guidOf("73646976-0000-0010-8000-00aa00389b71")
	mfAdvancedProcessing    = guidOf("0f81da2c-b537-4672-a8b2-a681b17307a3")
	iidIMFMediaSource       = guidOf("279a808d-aec7-40c8-9c6b-a6b492c78a66")
	mfFormatMJPG            = videoFormat("MJPG")
	mfFormatYUY2            = videoFormat("YUY2")
)

const (
	mfVersion            = 0x00020070
	mfFirstVideoStream   = 0xFFFFFFFC
	mfAllStreams         = 0xFFFFFFFE
	mfReaderEndOfStream  = 0x2
	mfReaderError        = 0x1
	coinitMultithreaded  = 0x0
	rpcEChangedMode      = 0x80010106
	comRelease           = 2
	attrGetUINT64        = 8
	attrGetGUID          = 10
	attrGetAllocatedStr  = 13
	attrSetUINT32        = 21
	attrSetUINT64        = 22
	attrSetGUID          = 24
	activateActivate     = 33
	readerGetNativeType  = 5
	readerGetCurrentType = 6
	readerSetCurrentType = 7
	readerReadSample     = 9
	readerFlush          = 10
	sampleToContiguous   = 41
	bufferLock           = 3
	bufferUnlock         = 4
	sourceShutdown       = 12
)

// comCall calls a COM object's method by its place in the object's vtable.
func comCall(obj uintptr, method int, args ...uintptr) uintptr {
	p := *(*unsafe.Pointer)(unsafe.Pointer(&obj))
	vtbl := *(*unsafe.Pointer)(p)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(method)*unsafe.Sizeof(uintptr(0))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{obj}, args...)...)
	return r
}

func comRel(obj uintptr) {
	if obj != 0 {
		comCall(obj, comRelease)
	}
}

func mfFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrErr(what string, hr uintptr) error { return fmt.Errorf("%s: HRESULT 0x%08x", what, uint32(hr)) }

// u64 is a 64-bit argument as a call takes it: one word, or two on 32-bit.
func u64(v uint64) []uintptr {
	if unsafe.Sizeof(uintptr(0)) == 4 {
		return []uintptr{uintptr(uint32(v)), uintptr(uint32(v >> 32))}
	}
	return []uintptr{uintptr(v)}
}

var (
	mfOnce sync.Once
	mfErr  error
)

// mfStart starts COM (multithreaded) and Media Foundation, once.
func mfStart() error {
	mfOnce.Do(func() {
		for _, p := range []*syscall.LazyProc{procMFStartup, procMFEnumDeviceSources, procMFCreateSourceReaderFromMediaSource} {
			if err := p.Find(); err != nil {
				mfErr = errors.New("this Windows has no Media Foundation (an N edition, or a server without its media feature)")
				return
			}
		}
		if hr, _, _ := procCoInitializeEx.Call(0, coinitMultithreaded); mfFailed(hr) && hr != rpcEChangedMode {
			mfErr = hrErr("CoInitializeEx", hr)
			return
		}
		if hr, _, _ := procMFStartup.Call(mfVersion, 0); mfFailed(hr) {
			mfErr = hrErr("MFStartup", hr)
		}
	})
	return mfErr
}

// mfCameras are the host's video capture devices (IMFActivate each, to
// release) and their names.
func mfCameras() ([]uintptr, []string, error) {
	var attrs uintptr
	if hr, _, _ := procMFCreateAttributes.Call(uintptr(unsafe.Pointer(&attrs)), 1); mfFailed(hr) {
		return nil, nil, hrErr("MFCreateAttributes", hr)
	}
	defer comRel(attrs)
	if hr := comCall(attrs, attrSetGUID, uintptr(unsafe.Pointer(mfDevsourceSourceType)), uintptr(unsafe.Pointer(mfDevsourceVidcap))); mfFailed(hr) {
		return nil, nil, hrErr("SetGUID", hr)
	}
	var list uintptr
	var n uint32
	if hr, _, _ := procMFEnumDeviceSources.Call(attrs, uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&n))); mfFailed(hr) {
		return nil, nil, hrErr("MFEnumDeviceSources", hr)
	}
	if list == 0 {
		return nil, nil, nil
	}
	defer procCoTaskMemFree.Call(list) //nolint:errcheck // a free
	base := *(*unsafe.Pointer)(unsafe.Pointer(&list))
	devs := unsafe.Slice((*uintptr)(base), n)
	out := make([]uintptr, 0, n)
	names := make([]string, 0, n)
	for _, d := range devs {
		name := fmt.Sprintf("camera %d", len(out))
		var s uintptr
		var cch uint32
		if hr := comCall(d, attrGetAllocatedStr, uintptr(unsafe.Pointer(mfDevsourceFriendlyName)), uintptr(unsafe.Pointer(&s)),
			uintptr(unsafe.Pointer(&cch))); !mfFailed(hr) && s != 0 {
			sp := *(*unsafe.Pointer)(unsafe.Pointer(&s))
			name = syscall.UTF16ToString(unsafe.Slice((*uint16)(sp), cch))
			procCoTaskMemFree.Call(s) //nolint:errcheck // a free
		}
		out = append(out, d)
		names = append(names, name)
	}
	return out, names, nil
}

// openHostCam opens the camera device names (a part of its name; none:
// the first).
func openHostCam(device string, w, h, fps, quality int) (camSource, error) {
	if err := mfStart(); err != nil {
		return nil, err
	}
	devs, names, err := mfCameras()
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, d := range devs {
			comRel(d)
		}
	}()
	if len(devs) == 0 {
		return nil, errors.New("the host has no camera: Media Foundation finds no video capture device")
	}
	inputs := make([]micInput, len(names))
	for i, n := range names {
		inputs[i] = micInput{name: n}
	}
	i, err := pickMicInput(inputs, device)
	if err != nil {
		return nil, err
	}
	i = max(i, 0)
	c := &mfCam{name: names[i], quality: quality}
	if hr := comCall(devs[i], activateActivate, uintptr(unsafe.Pointer(iidIMFMediaSource)), uintptr(unsafe.Pointer(&c.source))); mfFailed(hr) {
		return nil, fmt.Errorf("%s: %w", c.name, hrErr("opening it (another program may use it)", hr))
	}
	var attrs uintptr
	if hr, _, _ := procMFCreateAttributes.Call(uintptr(unsafe.Pointer(&attrs)), 1); mfFailed(hr) {
		c.release()
		return nil, hrErr("MFCreateAttributes", hr)
	}
	comCall(attrs, attrSetUINT32, uintptr(unsafe.Pointer(mfAdvancedProcessing)), 1)
	hr, _, _ := procMFCreateSourceReaderFromMediaSource.Call(c.source, attrs, uintptr(unsafe.Pointer(&c.reader)))
	comRel(attrs)
	if mfFailed(hr) {
		c.release()
		return nil, hrErr("MFCreateSourceReaderFromMediaSource", hr)
	}
	if err := c.pickType(w, h, fps); err != nil {
		c.release()
		return nil, fmt.Errorf("%s: %w", c.name, err)
	}
	return c, nil
}

// mfCam is an open camera. A Frame holds mu while it runs; Close says
// closed, flushes its reader (a Frame waiting returns), shuts its source
// down, and releases it.
type mfCam struct {
	mu      sync.Mutex
	name    string
	source  uintptr
	reader  uintptr
	w, h    int
	jpeg    bool
	quality int
	closed  atomic.Bool
}

// pickType sets the reader's type: the camera's Motion-JPEG nearest w by h
// (its rate fps or more, else its fastest), else YUY2 at the nearest size
// it gives (converted by the reader).
func (c *mfCam) pickType(w, h, fps int) error {
	type native struct {
		mt    uintptr
		mjpeg bool
		w, h  int
		rate  float64
		score int
	}
	var all []native
	defer func() {
		for _, n := range all {
			comRel(n.mt)
		}
	}()
	for i := uintptr(0); ; i++ {
		var mt uintptr
		if hr := comCall(c.reader, readerGetNativeType, mfFirstVideoStream, i, uintptr(unsafe.Pointer(&mt))); mfFailed(hr) {
			break
		}
		var sub comGUID
		var size, rate uint64
		comCall(mt, attrGetGUID, uintptr(unsafe.Pointer(mfMtSubtype)), uintptr(unsafe.Pointer(&sub)))
		comCall(mt, attrGetUINT64, uintptr(unsafe.Pointer(mfMtFrameSize)), uintptr(unsafe.Pointer(&size)))
		comCall(mt, attrGetUINT64, uintptr(unsafe.Pointer(mfMtFrameRate)), uintptr(unsafe.Pointer(&rate)))
		n := native{mt: mt, mjpeg: sub == *mfFormatMJPG, w: int(size >> 32), h: int(uint32(size))}
		if den := uint32(rate); den != 0 {
			n.rate = float64(rate>>32) / float64(den)
		}
		n.score = absInt(n.w-w) + absInt(n.h-h)
		if n.rate+0.5 < float64(fps) {
			n.score += 100_000
		}
		all = append(all, n)
	}
	if len(all) == 0 {
		return errors.New("it says no video format")
	}
	best := -1
	for i, n := range all {
		if n.mjpeg && (best < 0 || n.score < all[best].score) {
			best = i
		}
	}
	if best >= 0 {
		if hr := comCall(c.reader, readerSetCurrentType, mfFirstVideoStream, 0, all[best].mt); !mfFailed(hr) {
			c.jpeg = true
			c.w, c.h = all[best].w, all[best].h
			return nil
		}
	}
	// YUY2 at the nearest size it gives, the reader converting.
	near := 0
	for i, n := range all {
		if n.score < all[near].score {
			near = i
		}
	}
	var mt uintptr
	if hr, _, _ := procMFCreateMediaType.Call(uintptr(unsafe.Pointer(&mt))); mfFailed(hr) {
		return hrErr("MFCreateMediaType", hr)
	}
	defer comRel(mt)
	comCall(mt, attrSetGUID, uintptr(unsafe.Pointer(mfMtMajorType)), uintptr(unsafe.Pointer(mfMediaTypeVideo)))
	comCall(mt, attrSetGUID, uintptr(unsafe.Pointer(mfMtSubtype)), uintptr(unsafe.Pointer(mfFormatYUY2)))
	comCall(mt, attrSetUINT64, append([]uintptr{uintptr(unsafe.Pointer(mfMtFrameSize))}, u64(uint64(all[near].w)<<32|uint64(all[near].h))...)...)
	if hr := comCall(c.reader, readerSetCurrentType, mfFirstVideoStream, 0, mt); mfFailed(hr) {
		return hrErr("setting its pictures' format", hr)
	}
	var cur uintptr
	c.w, c.h = all[near].w, all[near].h
	if hr := comCall(c.reader, readerGetCurrentType, mfFirstVideoStream, uintptr(unsafe.Pointer(&cur))); !mfFailed(hr) {
		var size uint64
		comCall(cur, attrGetUINT64, uintptr(unsafe.Pointer(mfMtFrameSize)), uintptr(unsafe.Pointer(&size)))
		if size != 0 {
			c.w, c.h = int(size>>32), int(uint32(size))
		}
		comRel(cur)
	}
	return nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func (c *mfCam) Name() string     { return c.name }
func (c *mfCam) Size() (int, int) { return c.w, c.h }

func (c *mfCam) Frame() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if c.closed.Load() || c.reader == 0 {
			return nil, io.EOF
		}
		var stream, flags uint32
		var ts int64
		var sample uintptr
		hr := comCall(c.reader, readerReadSample, mfFirstVideoStream, 0, uintptr(unsafe.Pointer(&stream)), uintptr(unsafe.Pointer(&flags)),
			uintptr(unsafe.Pointer(&ts)), uintptr(unsafe.Pointer(&sample)))
		if c.closed.Load() {
			comRel(sample)
			return nil, io.EOF
		}
		if mfFailed(hr) {
			comRel(sample)
			return nil, hrErr("reading a picture", hr)
		}
		if flags&mfReaderError != 0 {
			comRel(sample)
			return nil, errors.New("it failed (unplugged, or taken)")
		}
		if flags&mfReaderEndOfStream != 0 {
			comRel(sample)
			return nil, io.EOF
		}
		if sample == 0 {
			continue
		}
		pic, err := sampleBytes(sample)
		comRel(sample)
		if err != nil {
			return nil, err
		}
		if len(pic) == 0 {
			continue
		}
		if c.jpeg {
			return withHuffman(pic), nil
		}
		return yuyvJPEG(pic, c.w, c.h, c.quality)
	}
}

// sampleBytes copies a sample's bytes out.
func sampleBytes(sample uintptr) ([]byte, error) {
	var buf uintptr
	if hr := comCall(sample, sampleToContiguous, uintptr(unsafe.Pointer(&buf))); mfFailed(hr) {
		return nil, hrErr("a picture's buffer", hr)
	}
	defer comRel(buf)
	var data uintptr
	var maxLen, curLen uint32
	if hr := comCall(buf, bufferLock, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&maxLen)), uintptr(unsafe.Pointer(&curLen))); mfFailed(hr) {
		return nil, hrErr("locking a picture", hr)
	}
	defer comCall(buf, bufferUnlock)
	if data == 0 || curLen == 0 {
		return nil, nil
	}
	p := *(*unsafe.Pointer)(unsafe.Pointer(&data))
	return append([]byte(nil), unsafe.Slice((*byte)(p), curLen)...), nil
}

func (c *mfCam) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	// The reader and source go only under mu: while a Frame waits, they are
	// there.
	if c.reader != 0 {
		comCall(c.reader, readerFlush, mfAllStreams)
	}
	if c.source != 0 {
		comCall(c.source, sourceShutdown)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.release()
	return nil
}

func (c *mfCam) release() {
	comRel(c.reader)
	c.reader = 0
	if c.source != 0 {
		comCall(c.source, sourceShutdown)
		comRel(c.source)
		c.source = 0
	}
}

// hostVideoInputs are the host's cameras: each one's formats, sizes and
// fastest rate, as Media Foundation says them (each one's source made to
// ask it, and shut down again, the camera not started).
func hostVideoInputs() ([]videoInput, error) {
	if err := mfStart(); err != nil {
		return nil, err
	}
	devs, names, err := mfCameras()
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, d := range devs {
			comRel(d)
		}
	}()
	out := make([]videoInput, 0, len(devs))
	for i, d := range devs {
		in := videoInput{name: names[i], isDefault: i == 0}
		describeMF(d, &in)
		out = append(out, in)
	}
	return out, nil
}

// describeMF reads a camera's native formats: their names, sizes and rates.
func describeMF(dev uintptr, in *videoInput) {
	var source uintptr
	if hr := comCall(dev, activateActivate, uintptr(unsafe.Pointer(iidIMFMediaSource)), uintptr(unsafe.Pointer(&source))); mfFailed(hr) {
		return
	}
	defer func() {
		comCall(source, sourceShutdown)
		comRel(source)
	}()
	var reader uintptr
	if hr, _, _ := procMFCreateSourceReaderFromMediaSource.Call(source, 0, uintptr(unsafe.Pointer(&reader))); mfFailed(hr) {
		return
	}
	defer comRel(reader)
	for i := uintptr(0); ; i++ {
		var mt uintptr
		if hr := comCall(reader, readerGetNativeType, mfFirstVideoStream, i, uintptr(unsafe.Pointer(&mt))); mfFailed(hr) {
			break
		}
		var sub comGUID
		var size, rate uint64
		comCall(mt, attrGetGUID, uintptr(unsafe.Pointer(mfMtSubtype)), uintptr(unsafe.Pointer(&sub)))
		comCall(mt, attrGetUINT64, uintptr(unsafe.Pointer(mfMtFrameSize)), uintptr(unsafe.Pointer(&size)))
		comCall(mt, attrGetUINT64, uintptr(unsafe.Pointer(mfMtFrameRate)), uintptr(unsafe.Pointer(&rate)))
		comRel(mt)
		in.formats = append(in.formats, mfFormatName(sub))
		if size != 0 {
			in.sizes = append(in.sizes, [2]int{int(size >> 32), int(uint32(size))})
		}
		if den := uint32(rate); den != 0 {
			in.fps = max(in.fps, float64(rate>>32)/float64(den))
		}
	}
}

// mfFormatName is a video format's name: its FOURCC where it is one (MJPG,
// YUY2, NV12), the RGB ones by name, else its GUID's first part.
func mfFormatName(g comGUID) string {
	switch g.Data1 {
	case 0x16:
		return "RGB32"
	case 0x14:
		return "RGB24"
	case 0x15:
		return "ARGB32"
	}
	b := []byte{byte(g.Data1), byte(g.Data1 >> 8), byte(g.Data1 >> 16), byte(g.Data1 >> 24)}
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return fmt.Sprintf("%08x", g.Data1)
		}
	}
	return strings.TrimSpace(string(b))
}
