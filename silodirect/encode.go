package silodirect

import (
	"encoding/json"

	"github.com/darthShadow/shunpike/device"
)

// The names this adapter gives the core's labels are contract v2's. They live
// here and nowhere else; contract/v2.schema.json lists the values they produce and
// the encoder's test checks every encoded value against it.
var (
	// actionTypes names each action kind.
	actionTypes = map[device.ActionKind]string{
		device.ActionCredential: "enroll",
		device.ActionRefused:    "refresh_capability",
		device.ActionFallback:   "replan",
		device.ActionStop:       "stop_direct_only",
		device.ActionReopen:     "reopen_plans",
	}
	// credentialReasons renames the core's credential reasons; every other one passes.
	credentialReasons = map[string]string{"policy_changed": "connection_path_changed"}
	// adviceReasons renames the core's advice reasons; every other one passes.
	adviceReasons = map[string]string{"no_credential": "not_enrolled", "host_unavailable": "capability_unavailable"}
)

func rename(table map[string]string, label string) string {
	if v, ok := table[label]; ok {
		return v
	}
	return label
}

type planRoute struct {
	Plan           json.RawMessage `json:"plan"`
	PlanID         string          `json:"plan_id"`
	Executor       string          `json:"executor"`
	MediaTransport string          `json:"media_transport"`
	RequireHTTP11  bool            `json:"require_http11"`
	Handle         string          `json:"handle"`
}

// transportAdvice is the answer of MediaTransport: the transport for a start body, why a
// device that is not Direct is not, and whether a direct_only device must stop.
type transportAdvice struct {
	MediaTransport string `json:"media_transport"`
	Reason         string `json:"reason,omitempty"`
	Stop           bool   `json:"stop"`
}

type probeRoute struct {
	URL string `json:"url"`
}

type actionHead struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Generation int64  `json:"generation"`
}

type enrollAction struct {
	actionHead
	EnrollID       string `json:"enroll_id"`
	Reason         string `json:"reason"`
	NodeKey        string `json:"node_key"`
	ConnectionPath string `json:"connection_path"`
}

type refreshAction struct {
	actionHead
	Operation string `json:"operation"`
	Status    int    `json:"status"`
}

type replanAction struct {
	actionHead
	PlanID         string `json:"plan_id"`
	MediaTransport string `json:"media_transport"`
	RequireHTTP11  bool   `json:"require_http11"`
	Reason         string `json:"reason"`
}

type stopAction struct {
	actionHead
	PlanID string `json:"plan_id"`
	Reason string `json:"reason"`
}

type reopenAction struct {
	actionHead
	PlanIDs []string `json:"plan_ids"`
}

// encodeAction maps one core action to its contract v2 shape. connectionPath is the
// device's current connection path, which an enroll action carries. A kind the
// encoder does not know returns false.
func encodeAction(a device.Action, connectionPath string) (any, bool) {
	typ, ok := actionTypes[a.Kind]
	if !ok {
		return nil, false
	}
	head := actionHead{ID: a.ID, Type: typ, Generation: a.Generation}
	switch a.Kind {
	case device.ActionCredential:
		return enrollAction{head, a.RequestID, rename(credentialReasons, a.Reason), a.NodeKey, connectionPath}, true
	case device.ActionRefused:
		return refreshAction{head, a.Op, a.Status}, true
	case device.ActionFallback:
		return replanAction{head, a.RouteID, "regular", a.RequireHTTP11, a.Reason}, true
	case device.ActionStop:
		return stopAction{head, a.RouteID, a.Reason}, true
	case device.ActionReopen:
		ids := append([]string{}, a.RouteIDs...)
		return reopenAction{head, ids}, true
	}
	return nil, false
}

type statusJSON struct {
	Generation   int64    `json:"generation"`
	Engine       string   `json:"engine"`
	Path         string   `json:"path"`
	Advice       string   `json:"advice"`
	AdviceReason string   `json:"advice_reason"`
	Facts        []string `json:"facts"`
	LowPower     bool     `json:"low_power"`
	Offered      bool     `json:"offered"`
	Refusal      string   `json:"refusal"`
	Enrolled     bool     `json:"enrolled"`
	Actions      []any    `json:"actions"`
}

// encodeStatus returns the Status JSON of st. facts and actions are arrays, never null.
func encodeStatus(st device.Status, connectionPath string) []byte {
	out := statusJSON{
		Generation: st.Generation, Engine: st.Engine, Path: st.Path, Advice: st.Advice,
		AdviceReason: rename(adviceReasons, st.AdviceReason),
		Facts:        append([]string{}, st.Facts...), LowPower: st.LowPower, Actions: []any{},
		Offered: st.Offered, Refusal: rename(adviceReasons, st.Refusal), Enrolled: st.Enrolled,
	}
	for _, a := range st.Actions {
		if enc, ok := encodeAction(a, connectionPath); ok {
			out.Actions = append(out.Actions, enc)
		}
	}
	b, _ := json.Marshal(out)
	return b
}
