package main

import (
	"errors"
	"log"
	"regexp"
	"unsafe"

	"github.com/ebitengine/purego"
)

// A compositor hands over its pictures in DMA-BUFs, which OpenGL uses without a
// copy. NVIDIA's driver can't take them as normal textures when their layout is
// linear. It says so in its list of layouts, but glupload (1.24 to 1.28) tries
// anyway and misses the OpenGL error, so the picture stays black. sourceWatch
// drops such buffers instead. At the start the next way takes over then, and in
// a running cast the source has to send shared memory.

var errLinear = errors.New("the graphics driver can't import the linear buffers of the screen")

var (
	gstIsDMABuf        func(mem uintptr) bool
	gstGLFilterContext func(filter uintptr) uintptr
	gstGLPlatform      func(context uintptr) uint32
	gstGLDisplay       func(context uintptr) uintptr
	gstGLProcAddress   func(context uintptr, name string) uintptr
	gstGLDisplayEGL    func(display uintptr) uintptr
	gstGLHandle        func(display uintptr) uintptr
)

var loadGstGL = loadOnce(func() error {
	for name, fns := range map[string]map[string]any{
		"libgstallocators-1.0.so.0": {"gst_is_dmabuf_memory": &gstIsDMABuf},
		"libgstgl-1.0.so.0": {
			"gst_gl_base_filter_get_gl_context": &gstGLFilterContext, "gst_gl_context_get_gl_platform": &gstGLPlatform,
			"gst_gl_context_get_display": &gstGLDisplay, "gst_gl_context_get_proc_address": &gstGLProcAddress,
			"gst_gl_display_egl_from_gl_display": &gstGLDisplayEGL, "gst_gl_display_get_handle": &gstGLHandle,
		},
	} {
		lib, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			return err
		}
		for sym, fn := range fns {
			purego.RegisterLibFunc(fn, lib, sym)
		}
	}
	return nil
})

// tiledLayout matches caps with a layout other than linear, which is 0 or left
// out.
var tiledLayout = regexp.MustCompile(`drm-format=[^,;]*:0x0*[1-9a-fA-F]`)

func isTiled(caps uintptr) bool {
	s := gstCapsToString(caps)
	defer gstFree(unsafe.Pointer(s))
	return tiledLayout.MatchString(goString(s))
}

// isDMABuf reports whether the memory of a buffer is a DMA-BUF. Tests replace it.
var isDMABuf = func(mem uintptr) bool { return mem != 0 && gstIsDMABuf(mem) }

// linearStaysBlack reports whether the driver behind a glupload can't take
// linear pictures as normal textures. known is false while glupload has no
// OpenGL context. Tests replace it.
var linearStaysBlack = func(upload uintptr) (black, known bool) {
	context := gstGLFilterContext(upload)
	if context == 0 {
		return false, false
	}
	defer gstObjectUnref(context)
	const platformEGL = 1 << 0 // the only one glupload imports DMA-BUFs on
	if gstGLPlatform(context) != platformEGL {
		return false, true
	}
	address := gstGLProcAddress(context, "eglQueryDmaBufModifiersEXT")
	if address == 0 {
		return false, true
	}
	var query func(display uintptr, format, size int32, layouts *uint64, external *uint32, n *int32) uint32
	purego.RegisterFunc(&query, address)
	display := gstGLDisplay(context)
	defer gstObjectUnref(display)
	egl := gstGLDisplayEGL(display)
	if egl == 0 {
		return false, true
	}
	defer gstObjectUnref(egl)
	// XR24 stands for all RGB formats, the driver treats them alike.
	const xr24 = 'X' | 'R'<<8 | '2'<<16 | '4'<<24
	var n int32
	if query(gstGLHandle(egl), xr24, 0, nil, nil, &n) == 0 || n <= 0 {
		return false, true
	}
	layouts, external := make([]uint64, n), make([]uint32, n)
	if query(gstGLHandle(egl), xr24, n, &layouts[0], &external[0], &n) == 0 {
		return false, true
	}
	for i, layout := range layouts[:n] {
		if layout == 0 {
			return external[i] != 0, true
		}
	}
	return false, true
}

// linearCheck finds the buffers that glupload would turn black. It belongs to
// the streaming thread.
type linearCheck struct {
	upload       uintptr // ref to the glupload of the pipeline, 0 without one
	tiled        bool    // the layout in the current caps
	black, known bool    // result of linearStaysBlack
}

// watchUpload makes w drop the buffers that the glupload named "upload" would
// turn black.
func (w *sourceWatch) watchUpload(pipe uintptr) {
	upload := gstBinGetByName(pipe, "upload")
	if upload == 0 {
		return
	}
	if err := loadGstGL(); err != nil {
		log.Printf("can't check the buffers of the screen: %v", err)
		gstObjectUnref(upload)
		return
	}
	w.linear.upload = upload
}

// staysBlack reports whether the picture in mem would. Only a linear DMA-BUF
// gets as far as asking the driver, and only once.
func (c *linearCheck) staysBlack(mem uintptr) bool {
	if c.upload == 0 || c.tiled || !isDMABuf(mem) {
		return false
	}
	if !c.known {
		c.black, c.known = linearStaysBlack(c.upload)
	}
	return c.black
}

// stopSource stops pipewiresrc for a reconnect. Before GStreamer 1.28 a glupload
// that has worked with one kind of buffer can refuse all others from then on,
// so it starts over with the source, which may send another kind.
func (w *sourceWatch) stopSource() {
	gstElementSetState(w.src, gstStateNull)
	if _, minor, _ := gstRelease(); w.linear.upload != 0 && minor < 28 {
		gstElementSetState(w.linear.upload, gstStateNull)
	}
}

// useSharedMemory reconnects the source without DMA-BUFs. It returns false when
// that has been tried before.
func (w *sourceWatch) useSharedMemory(p *gstPipeline) bool {
	if w.inMemory {
		return false
	}
	w.inMemory = true
	w.awaitsMemory.Store(true)
	log.Printf("%v, asking for shared memory", errLinear)
	capture := gstBinGetByName(p.pipe, "capture")
	if capture == 0 {
		return false
	}
	gstUtilSetObjectArg(capture, "caps", captureMemory)
	gstObjectUnref(capture)
	w.renegotiate(p)
	return true
}
