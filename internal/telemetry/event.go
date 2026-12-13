package telemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Event contains the metadata displayed by the dashboard. Request and response
// bodies deliberately have no representation in the telemetry store.
type Attempt struct {
	Backend string `json:"backend"`
	Status  int    `json:"status,omitempty"`
	Reason  string `json:"reason"`
}
type Event struct {
	Native        *NativeOutcome `json:"native,omitempty"`
	WorkType      string         `json:"work_type,omitempty"`
	SelectedModel string         `json:"selected_model,omitempty"`

	Destination      string    `json:"destination,omitempty"`
	Attempts         []Attempt `json:"attempts,omitempty"`
	ID               string    `json:"id"`
	Timestamp        time.Time `json:"timestamp"`
	Cwd              string    `json:"cwd"`
	RepoRoot         string    `json:"repo_root"`
	Harness          string    `json:"harness"`
	Stage            string    `json:"stage"`
	Tier             string    `json:"tier"`
	Confidence       float64   `json:"confidence"`
	Reason           string    `json:"reason"`
	MatchedRule      string    `json:"matched_rule,omitempty"`
	DecisionBackend  string    `json:"decision_backend"`
	DecisionMS       float64   `json:"decision_ms"`
	Backend          string    `json:"backend"`
	Status           int       `json:"status"`
	InputTokens      int       `json:"input_tokens"`
	CacheReadTokens  int       `json:"cache_read_tokens"`
	OutputTokens     int       `json:"output_tokens"`
	TTFTMS           float64   `json:"ttft_ms"`
	DurationMS       float64   `json:"duration_ms"`
	Failovers        int       `json:"failovers"`
	DecisionFallback bool      `json:"decision_fallback"`
	PrivacyBlocked   bool      `json:"privacy_blocked"`
	Protocol         string    `json:"protocol"`

	// Extensions holds plugin data keyed by namespace. An image job's ID is
	// Extensions["images"].job_id; see JobID.
	Extensions        map[string]json.RawMessage `json:"extensions,omitempty"`
	DroppedExtensions []string                   `json:"dropped_extensions,omitempty"`
}

// imagesNamespace and jobIDKey locate an image job's ID in Extensions.
const (
	imagesNamespace = "images"
	jobIDKey        = "job_id"
)

// JobID returns Extensions["images"].job_id when it is a string, otherwise "".
func (e Event) JobID() string {
	raw, ok := e.Extensions[imagesNamespace]
	if !ok {
		return ""
	}
	var x struct {
		JobID json.RawMessage `json:"job_id"`
	}
	var id string
	if json.Unmarshal(raw, &x) != nil || json.Unmarshal(x.JobID, &id) != nil {
		return ""
	}
	return id
}

// eventFields has Event's fields without its methods, so the JSON methods
// below do not call themselves.
type eventFields Event

// MarshalJSON also writes the job ID at the top level as "job_id", the key
// that stats traces, get_traces and older dashboards read. A missing or
// malformed job ID is left out rather than failing: an error here would lose
// a whole batch of events in persist.
func (e Event) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		eventFields
		JobID string `json:"job_id,omitempty"`
	}{eventFields(e), e.JobID()})
}

// UnmarshalJSON maps a top-level "job_id", written by rows before the ID
// moved into Extensions, to Extensions["images"].job_id. It keeps the other
// keys in that object. When both are present the extension wins.
func (e *Event) UnmarshalJSON(data []byte) error {
	var x struct {
		eventFields
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(data, &x); err != nil {
		return err
	}
	*e = Event(x.eventFields)
	if x.JobID == "" {
		return nil
	}
	obj := map[string]json.RawMessage{}
	if raw, ok := e.Extensions[imagesNamespace]; ok {
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			// Not an object: leave the stored value as it is.
			return nil
		}
		if _, ok := obj[jobIDKey]; ok {
			return nil
		}
	}
	id, err := json.Marshal(x.JobID)
	if err != nil {
		return err
	}
	obj[jobIDKey] = id
	merged, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	if e.Extensions == nil {
		e.Extensions = make(map[string]json.RawMessage, 1)
	}
	e.Extensions[imagesNamespace] = merged
	return nil
}

// Optional measurements stay absent when a native harness did not report them.
type NativeOutcome struct {
	ElapsedSource    string   `json:"elapsed_source,omitempty"`
	SessionID        string   `json:"session_id,omitempty"`
	TurnID           string   `json:"turn_id,omitempty"`
	GroupID          string   `json:"group_id,omitempty"`
	Status           string   `json:"status"`
	Model            string   `json:"model,omitempty"`
	ElapsedMS        *int64   `json:"elapsed_ms,omitempty"`
	InputTokens      *int64   `json:"input_tokens,omitempty"`
	OutputTokens     *int64   `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64   `json:"cache_write_tokens,omitempty"`
	ThinkingTokens   *int64   `json:"thinking_tokens,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
}

type Path struct {
	Cwd      string `json:"cwd"`
	RepoRoot string `json:"repo_root"`
}

type Filter struct {
	Root, Harness, Tier, Stage string
	Exact                      bool
	Since, Until               time.Time
	Status                     int
}

// pathKey normalizes separators and Windows case independently of the host
// running a query. Keep POSIX backslashes literal and UNC shares distinct.
func pathKey(value string) string {
	if value == "" {
		return ""
	}
	if (len(value) >= 2 && value[1] == ':') || strings.HasPrefix(value, `\\`) || strings.HasPrefix(value, "//") {
		value = strings.ToLower(strings.ReplaceAll(value, `\`, "/"))
		if strings.HasPrefix(value, "//") {
			return "/" + path.Clean(value)
		}
		if len(value) == 3 && value[2] == '/' {
			return value[:2]
		}
	}
	return path.Clean(value)
}

func (f Filter) Match(e Event) bool {
	if f.Root != "" {
		root, cwd := pathKey(f.Root), pathKey(e.Cwd)
		if cwd != root && (f.Exact || !strings.HasPrefix(cwd, strings.TrimSuffix(root, "/")+"/")) {
			return false
		}
	}
	return (f.Since.IsZero() || !e.Timestamp.Before(f.Since)) &&
		(f.Until.IsZero() || !e.Timestamp.After(f.Until)) &&
		(f.Harness == "" || f.Harness == e.Harness) &&
		(f.Tier == "" || f.Tier == e.Tier) &&
		(f.Stage == "" || f.Stage == e.Stage) &&
		(f.Status == 0 || f.Status == e.Status)
}

func ParseFilter(v url.Values) (Filter, error) {
	f := Filter{Root: v.Get("root"), Harness: v.Get("harness"), Tier: v.Get("tier"), Stage: v.Get("stage")}
	switch v.Get("exact") {
	case "", "0":
	case "1":
		f.Exact = true
	default:
		return f, errors.New("exact must be 0 or 1")
	}
	for k, dest := range map[string]*time.Time{"since": &f.Since, "until": &f.Until} {
		if s := v.Get(k); s != "" {
			t, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return f, errors.New(k + " must be RFC3339")
			}
			*dest = t
		}
	}
	if !f.Since.IsZero() && !f.Until.IsZero() && f.Since.After(f.Until) {
		return f, errors.New("since exceeds until")
	}
	if s := v.Get("status"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 100 || n > 599 {
			return f, errors.New("status must be an HTTP status code")
		}
		f.Status = n
	}
	return f, nil
}

// where uses a binary range to exploit the indexed directory key. The upper
// bound increments the trailing slash, so repo-a never includes repo-ab.
// Unlike LIKE patterns, percent and underscore in filenames stay literal.
func (f Filter) where() (string, []any) {
	var terms []string
	var args []any
	add := func(term string, values ...any) { terms = append(terms, term); args = append(args, values...) }
	if f.Root != "" {
		root := pathKey(f.Root)
		if f.Exact {
			add("cwd_key = ?", root)
		} else {
			base := strings.TrimSuffix(root, "/")
			add("(cwd_key = ? OR (cwd_key >= ? AND cwd_key < ?))", root, base+"/", base+"0")
		}
	}
	if !f.Since.IsZero() {
		add("timestamp >= ?", f.Since.UnixNano())
	}
	if !f.Until.IsZero() {
		add("timestamp <= ?", f.Until.UnixNano())
	}
	if f.Harness != "" {
		add("harness = ?", f.Harness)
	}
	if f.Tier != "" {
		add("tier = ?", f.Tier)
	}
	if f.Stage != "" {
		add("stage = ?", f.Stage)
	}
	if f.Status != 0 {
		add("status = ?", f.Status)
	}
	if len(terms) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(terms, " AND "), args
}

// MaxExtensionBytes caps one compacted extension value.
const MaxExtensionBytes = 4 << 10

// MaxExtensions caps the namespaces one event keeps. SanitizeExtensions keeps
// the first valid ones in sorted key order.
const MaxExtensions = 16

var extensionKey = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// SanitizeExtensions returns a new map holding only entries with a valid
// namespace key and a valid JSON value of at most MaxExtensionBytes once
// compacted, and at most MaxExtensions of them, plus one reason per dropped
// entry. The input is never modified.
// A rejected key may hold arbitrary text, so its reason never repeats it.
func SanitizeExtensions(in map[string]json.RawMessage) (map[string]json.RawMessage, []string) {
	if len(in) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out map[string]json.RawMessage
	var reasons []string
	for _, k := range keys {
		if !extensionKey.MatchString(k) {
			reasons = append(reasons, "invalid extension key")
			continue
		}
		var buf bytes.Buffer
		// json.Marshal would silently rewrite invalid UTF-8, so reject it.
		if err := json.Compact(&buf, in[k]); err != nil || buf.Len() == 0 || !utf8.Valid(buf.Bytes()) {
			reasons = append(reasons, k+": invalid JSON")
			continue
		}
		if buf.Len() > MaxExtensionBytes {
			reasons = append(reasons, k+": exceeds "+strconv.Itoa(MaxExtensionBytes)+" bytes")
			continue
		}
		if len(out) == MaxExtensions {
			reasons = append(reasons, k+": exceeds "+strconv.Itoa(MaxExtensions)+" extensions")
			continue
		}
		if out == nil {
			out = make(map[string]json.RawMessage, min(len(keys), MaxExtensions))
		}
		out[k] = json.RawMessage(buf.Bytes())
	}
	return out, reasons
}
