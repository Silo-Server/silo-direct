package silodirect

import (
	"encoding/json"

	"github.com/darthShadow/shunpike/device"
)

// The names this adapter gives the core's labels are contract v1's. They live
// here and nowhere else; contract/v1.schema.json lists the values they produce and
// the encoder's test checks every encoded value against it.
var (
	// actionTypes names each action kind.
	actionTypes = map[device.ActionKind]string{
		device.ActionCredential: "enroll",
		device.ActionRefused:    "refresh_capability",
		device.ActionFallback:   "replan",
		device.ActionStop:       "stop_direct_only",
		device.ActionSample:     "regular_sample",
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
	Plan          json.RawMessage `json:"plan"`
	Executor      string          `json:"executor"`
	RequireHTTP11 bool            `json:"require_http11"`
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

type refreshAction struct{ actionHead }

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
}

type sampleAction struct {
	actionHead
	SampleID      string `json:"sample_id"`
	PlanID        string `json:"plan_id"`
	MaxBytes      int64  `json:"max_bytes"`
	MaxMs         int64  `json:"max_ms"`
	RequireHTTP11 bool   `json:"require_http11"`
}

type reopenAction struct {
	actionHead
	PlanIDs []string `json:"plan_ids"`
}

// encodeAction maps one core action to its contract v1 shape. connectionPath is the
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
		return refreshAction{head}, true
	case device.ActionFallback:
		return replanAction{head, a.RouteID, "regular", a.RequireHTTP11, a.Reason}, true
	case device.ActionStop:
		return stopAction{head, a.RouteID}, true
	case device.ActionSample:
		return sampleAction{head, a.SampleID, a.RouteID, a.MaxBytes, a.MaxMs, a.RequireHTTP11}, true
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
	Actions      []any    `json:"actions"`
}

// encodeStatus returns the Status JSON of st. facts and actions are arrays, never null.
func encodeStatus(st device.Status, connectionPath string) []byte {
	out := statusJSON{
		Generation: st.Generation, Engine: st.Engine, Path: st.Path, Advice: st.Advice,
		AdviceReason: rename(adviceReasons, st.AdviceReason),
		Facts:        append([]string{}, st.Facts...), LowPower: st.LowPower, Actions: []any{},
	}
	for _, a := range st.Actions {
		if enc, ok := encodeAction(a, connectionPath); ok {
			out.Actions = append(out.Actions, enc)
		}
	}
	b, _ := json.Marshal(out)
	return b
}

type readingJSON struct {
	Class         string `json:"class"`
	KBPS          int64  `json:"kbps"`
	Bytes         int64  `json:"bytes"`
	MS            int64  `json:"ms"`
	StartedUnixMS int64  `json:"started_unix_ms"`
	Lanes         int    `json:"lanes"`
	Source        string `json:"source"`
	Protocol      string `json:"protocol"`
	LowerBound    bool   `json:"lower_bound"`
	SampleID      string `json:"sample_id"`
}

type comparedJSON struct {
	readingJSON
	AgeS int64 `json:"age_s"`
}

type comparisonJSON struct {
	Direct     *comparedJSON `json:"direct,omitempty"`
	Regular    *comparedJSON `json:"regular,omitempty"`
	Comparable bool          `json:"comparable"`
	Reason     string        `json:"reason"`
}

func encodeReading(r device.Reading) readingJSON {
	class := "regular"
	if r.Direct {
		class = "direct"
	}
	return readingJSON{
		Class: class, KBPS: r.Kbps, Bytes: r.Bytes, MS: r.Ms, StartedUnixMS: r.StartedUnixMs, Lanes: r.Lanes,
		Source: r.Source, Protocol: r.Protocol, LowerBound: r.LowerBound, SampleID: r.SampleID,
	}
}

func encodeCompared(c *device.ComparedReading) *comparedJSON {
	if c == nil {
		return nil
	}
	return &comparedJSON{readingJSON: encodeReading(c.Reading), AgeS: c.AgeS}
}

// encodeComparison returns the Comparison JSON of c.
func encodeComparison(c device.Comparison) []byte {
	b, _ := json.Marshal(comparisonJSON{
		Direct: encodeCompared(c.Direct), Regular: encodeCompared(c.Regular), Comparable: c.Comparable, Reason: c.Reason,
	})
	return b
}

// decodeReading reads Reading JSON into the core's Reading. Unknown fields are
// ignored; a class other than direct or regular is refused.
func decodeReading(s string) (device.Reading, error) {
	var in readingJSON
	if err := json.Unmarshal([]byte(s), &in); err != nil {
		return device.Reading{}, invalid("the reading is not the expected JSON")
	}
	if in.Class != "direct" && in.Class != "regular" {
		return device.Reading{}, invalid("a reading's class is direct or regular")
	}
	return device.Reading{
		Direct: in.Class == "direct", Kbps: in.KBPS, Bytes: in.Bytes, Ms: in.MS, StartedUnixMs: in.StartedUnixMS,
		Lanes: in.Lanes, Source: in.Source, Protocol: in.Protocol, LowerBound: in.LowerBound, SampleID: in.SampleID,
	}, nil
}
