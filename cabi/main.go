// Package main builds the C ABI of the silodirect facade as a c-archive
// (go build -buildmode=c-archive ./cabi). The Apple slices ship it.
//
// Conventions, the same for every export:
//
//   - A client is a uintptr_t handle from silodirect_new; 0 is never valid.
//   - A function that can fail returns a char* error and NULL on success. The
//     error is the facade's error text: a code, then optionally ": " and a
//     detail (stale, closed, plan_not_runnable, invalid_argument, not_ready,
//     internal). A result string comes back through a char** out-parameter.
//   - Every returned char* is allocated by this library. Free it with
//     silodirect_free, and nothing else.
//   - Strings in are NUL-terminated UTF-8 and stay the caller's.
//   - There are no callbacks. SetTrustVerifier is Android only and takes a
//     callback, so it has no export.
package main

/*
#include <stdint.h>
#include <stdlib.h>
*/
import "C"

import (
	"sync"
	"unsafe"

	"github.com/Silo-Server/silo-direct/silodirect"
)

// nodeKeyLen is the length of the node private key the facade holds.
const nodeKeyLen = 32

var (
	mu      sync.Mutex
	clients = map[uintptr]*silodirect.Client{}
	issued  uintptr // the last handle handed out
)

// get returns the client for h, or the error text that says why there is none:
// a handle that was issued and is gone is closed, any other is invalid.
func get(h C.uintptr_t) (*silodirect.Client, string) { return lookup(h, false) }

// lookup finds h under one lock. With retire it also removes the handle in the
// same critical section, so two closes cannot both get the client.
func lookup(h C.uintptr_t, retire bool) (*silodirect.Client, string) {
	mu.Lock()
	defer mu.Unlock()
	if c, ok := clients[uintptr(h)]; ok {
		if retire {
			delete(clients, uintptr(h))
		}
		return c, ""
	}
	if h != 0 && uintptr(h) <= issued {
		return nil, "closed"
	}
	return nil, "invalid_argument: unknown handle"
}

// errText returns the C error for err: NULL for nil.
func errText(err error) *C.char {
	if err == nil {
		return nil
	}
	return C.CString(err.Error())
}

//export silodirect_free
func silodirect_free(p unsafe.Pointer) { C.free(p) }

//export silodirect_new
func silodirect_new(baseURL, deviceID *C.char, nodeKey *C.uchar, nodeKeyN C.int, out *C.uintptr_t) *C.char {
	if out == nil {
		return C.CString("invalid_argument: out is NULL")
	}
	cfg := &silodirect.Config{BaseURL: C.GoString(baseURL), DeviceID: C.GoString(deviceID)}
	if nodeKey != nil && nodeKeyN > 0 {
		cfg.NodeKey = C.GoBytes(unsafe.Pointer(nodeKey), nodeKeyN)
	}
	c, err := silodirect.New(cfg)
	if err != nil {
		return errText(err)
	}
	mu.Lock()
	issued++
	clients[issued] = c
	*out = C.uintptr_t(issued)
	mu.Unlock()
	return nil
}

//export silodirect_set_capability
func silodirect_set_capability(h C.uintptr_t, doc *C.char) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.SetCapability(C.GoString(doc)))
}

//export silodirect_set_connection_path
func silodirect_set_connection_path(h C.uintptr_t, path *C.char) {
	if c, _ := get(h); c != nil {
		c.SetConnectionPath(C.GoString(path))
	}
}

//export silodirect_set_local_route
func silodirect_set_local_route(h C.uintptr_t, active C.int) {
	if c, _ := get(h); c != nil {
		c.SetLocalRoute(active != 0)
	}
}

//export silodirect_set_ticket
func silodirect_set_ticket(h C.uintptr_t, enrollID, ticket *C.char, expiresAtUnixMs C.longlong) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.SetTicket(C.GoString(enrollID), C.GoString(ticket), int64(expiresAtUnixMs)))
}

//export silodirect_enroll_failed
func silodirect_enroll_failed(h C.uintptr_t, enrollID, code *C.char) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.EnrollFailed(C.GoString(enrollID), C.GoString(code)))
}

//export silodirect_note_intent
func silodirect_note_intent(h C.uintptr_t, kind *C.char) {
	if c, _ := get(h); c != nil {
		c.NoteIntent(C.GoString(kind))
	}
}

// silodirect_media_transport returns "direct" or "regular", or NULL for a
// handle that is not open.
//
//export silodirect_media_transport
func silodirect_media_transport(h C.uintptr_t) *C.char {
	c, _ := get(h)
	if c == nil {
		return nil
	}
	return C.CString(c.MediaTransport())
}

//export silodirect_open_plan
func silodirect_open_plan(h C.uintptr_t, plan *C.char, out **C.char) *C.char {
	if out == nil {
		return C.CString("invalid_argument: out is NULL")
	}
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	route, err := c.OpenPlan(C.GoString(plan))
	if err != nil {
		return errText(err)
	}
	*out = C.CString(route)
	return nil
}

//export silodirect_close_plan
func silodirect_close_plan(h C.uintptr_t, planID *C.char) {
	if c, _ := get(h); c != nil {
		c.ClosePlan(C.GoString(planID))
	}
}

//export silodirect_open_probe
func silodirect_open_probe(h C.uintptr_t, sizeBytes C.longlong, out **C.char) *C.char {
	if out == nil {
		return C.CString("invalid_argument: out is NULL")
	}
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	route, err := c.OpenProbe(int64(sizeBytes))
	if err != nil {
		return errText(err)
	}
	*out = C.CString(route)
	return nil
}

//export silodirect_record_reading
func silodirect_record_reading(h C.uintptr_t, reading *C.char) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.RecordReading(C.GoString(reading)))
}

// silodirect_speed_comparison returns Comparison JSON, or NULL for a handle
// that is not open.
//
//export silodirect_speed_comparison
func silodirect_speed_comparison(h C.uintptr_t) *C.char {
	c, _ := get(h)
	if c == nil {
		return nil
	}
	return C.CString(c.SpeedComparison())
}

// silodirect_status returns Status JSON, or NULL for a handle that is not open.
//
//export silodirect_status
func silodirect_status(h C.uintptr_t) *C.char {
	c, _ := get(h)
	if c == nil {
		return nil
	}
	return C.CString(c.Status())
}

//export silodirect_wait_change
func silodirect_wait_change(h C.uintptr_t, timeoutMs C.longlong, generation *C.longlong) *C.char {
	if generation == nil {
		return C.CString("invalid_argument: generation is NULL")
	}
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	g, err := c.WaitChange(int64(timeoutMs))
	if err != nil {
		return errText(err)
	}
	*generation = C.longlong(g)
	return nil
}

// silodirect_close closes the client and retires its handle.
//
//export silodirect_close
func silodirect_close(h C.uintptr_t) *C.char {
	c, msg := lookup(h, true)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.Close())
}

// silodirect_node_key copies the 32-byte node private key into out, which
// holds at least 32 bytes, and returns 32. It returns 0 when the handle is not
// open or the client holds no key.
//
//export silodirect_node_key
func silodirect_node_key(h C.uintptr_t, out *C.uchar) C.int {
	c, _ := get(h)
	if c == nil {
		return 0
	}
	key := c.NodeKey()
	if len(key) != nodeKeyLen || out == nil {
		return 0
	}
	copy(unsafe.Slice((*byte)(unsafe.Pointer(out)), nodeKeyLen), key)
	return nodeKeyLen
}

//export silodirect_set_platform
func silodirect_set_platform(state *C.char) { silodirect.SetPlatform(C.GoString(state)) }

// main is required by -buildmode=c-archive and never runs.
func main() {}
