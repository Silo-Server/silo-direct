// Package main builds the C ABI of the silodirect facade as a c-archive
// (go build -buildmode=c-archive ./cabi). The Apple slices ship it.
//
// Conventions, the same for every export:
//
//   - A client is a uintptr_t handle from silodirect_new; 0 is never valid.
//   - A function that can fail returns a char* error and NULL on success. The
//     error is JSON, {"code":"<code>","detail":"<detail>"}, with no detail member
//     when there is none; the codes are stale, closed, plan_not_runnable,
//     invalid_argument, not_ready, cancelled and internal. A result string comes
//     back through a char** out-parameter.
//   - Every returned char* is allocated by this library. Free it with
//     silodirect_free, and nothing else.
//   - Strings in are NUL-terminated UTF-8 and stay the caller's.
//   - There are no callbacks. SetTrustVerifier and SetSocketBinder are Android
//     only and take a callback, so they have no export.
package main

/*
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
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

// fixed returns the error JSON for a code and a fixed detail, the shape the
// facade's own errors have.
func fixed(code, detail string) string {
	b, _ := json.Marshal(struct {
		Code   string `json:"code"`
		Detail string `json:"detail,omitempty"`
	}{code, detail})
	return string(b)
}

// get returns the client for h, or the error JSON that says why there is none:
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
		return nil, fixed("closed", "")
	}
	return nil, fixed("invalid_argument", "unknown handle")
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
		return C.CString(fixed("invalid_argument", "out is NULL"))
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

// silodirect_refresh_capability takes a capability document fetched again for the same
// sign-in, as silodirect_set_capability does, except that a credential refusal and the
// enrollment back-off hold while the document names the same Direct server details.
//
//export silodirect_refresh_capability
func silodirect_refresh_capability(h C.uintptr_t, doc *C.char) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.RefreshCapability(C.GoString(doc)))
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

//export silodirect_set_background_active
func silodirect_set_background_active(h C.uintptr_t, active C.bool) {
	if c, _ := get(h); c != nil {
		c.SetBackgroundActive(bool(active))
	}
}

// silodirect_set_keep_warm says whether the app wants the engine kept running for this
// client, while the app is in the foreground and this client's account is in use.
//
//export silodirect_set_keep_warm
func silodirect_set_keep_warm(h C.uintptr_t, on C.bool) {
	if c, _ := get(h); c != nil {
		c.SetKeepWarm(bool(on))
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

// silodirect_retry_enrollment ends a device_limit or capability_unavailable refusal, for
// a start or speed test the user asked for. It leaves a session_expired refusal.
//
//export silodirect_retry_enrollment
func silodirect_retry_enrollment(h C.uintptr_t) {
	if c, _ := get(h); c != nil {
		c.RetryEnrollment()
	}
}

//export silodirect_note_intent
func silodirect_note_intent(h C.uintptr_t, kind *C.char) {
	if c, _ := get(h); c != nil {
		c.NoteIntent(C.GoString(kind))
	}
}

// silodirect_media_transport returns TransportAdvice JSON through out. call_id
// names the call for silodirect_cancel.
//
//export silodirect_media_transport
func silodirect_media_transport(h C.uintptr_t, callID C.longlong, out **C.char) *C.char {
	if out == nil {
		return C.CString(fixed("invalid_argument", "out is NULL"))
	}
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	advice, err := c.MediaTransport(int64(callID))
	if err != nil {
		return errText(err)
	}
	*out = C.CString(advice)
	return nil
}

// silodirect_await_path waits, on an automatic device, for the bundle's search for a
// direct path, and counts as a play intent. It returns NULL once a start can be
// encoded. call_id names the call for silodirect_cancel.
//
//export silodirect_await_path
func silodirect_await_path(h C.uintptr_t, callID C.longlong) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.AwaitPath(int64(callID)))
}

// silodirect_cancel ends the call that holds call_id, or the call that starts with
// it next.
//
//export silodirect_cancel
func silodirect_cancel(h C.uintptr_t, callID C.longlong) {
	if c, _ := get(h); c != nil {
		c.Cancel(int64(callID))
	}
}

// silodirect_stage_plan takes playback_plan JSON and MediaAuthorization JSON and
// returns PlanRoute JSON through out, with the handle that the next three calls
// take. Nothing serves until silodirect_activate_plan.
//
//export silodirect_stage_plan
func silodirect_stage_plan(h C.uintptr_t, callID C.longlong, plan, authorization *C.char, out **C.char) *C.char {
	if out == nil {
		return C.CString(fixed("invalid_argument", "out is NULL"))
	}
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	route, err := c.StagePlan(int64(callID), C.GoString(plan), C.GoString(authorization))
	if err != nil {
		return errText(err)
	}
	*out = C.CString(route)
	return nil
}

//export silodirect_activate_plan
func silodirect_activate_plan(h C.uintptr_t, handle *C.char) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.ActivatePlan(C.GoString(handle)))
}

//export silodirect_update_authorization
func silodirect_update_authorization(h C.uintptr_t, handle, authorization *C.char) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.UpdateAuthorization(C.GoString(handle), C.GoString(authorization)))
}

//export silodirect_discard_plan
func silodirect_discard_plan(h C.uintptr_t, handle *C.char) {
	if c, _ := get(h); c != nil {
		c.DiscardPlan(C.GoString(handle))
	}
}

//export silodirect_close_plan
func silodirect_close_plan(h C.uintptr_t, handle *C.char) {
	if c, _ := get(h); c != nil {
		c.ClosePlan(C.GoString(handle))
	}
}

// silodirect_dismiss_action retires one pending action. plan_id is "" for the whole
// action, or names one plan of a reopen_plans action.
//
//export silodirect_dismiss_action
func silodirect_dismiss_action(h C.uintptr_t, actionID, planID *C.char) *C.char {
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	return errText(c.DismissAction(C.GoString(actionID), C.GoString(planID)))
}

//export silodirect_open_probe
func silodirect_open_probe(h C.uintptr_t, callID, sizeBytes C.longlong, authorization *C.char, out **C.char) *C.char {
	if out == nil {
		return C.CString(fixed("invalid_argument", "out is NULL"))
	}
	c, msg := get(h)
	if c == nil {
		return C.CString(msg)
	}
	route, err := c.OpenProbe(int64(callID), int64(sizeBytes), C.GoString(authorization))
	if err != nil {
		return errText(err)
	}
	*out = C.CString(route)
	return nil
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
		return C.CString(fixed("invalid_argument", "generation is NULL"))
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
