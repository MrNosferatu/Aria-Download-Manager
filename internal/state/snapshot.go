package state

import (
	"bytes"
	"encoding/json"
)

// Global is the transfer totals.
type Global struct {
	DownloadSpeed   int64 `json:"downloadSpeed"`
	UploadSpeed     int64 `json:"uploadSpeed"`
	NumActive       int64 `json:"numActive"`
	NumWaiting      int64 `json:"numWaiting"`
	NumStopped      int64 `json:"numStopped"`
	NumStoppedTotal int64 `json:"numStoppedTotal"`
}

// Counts is how many downloads are in each state.
type Counts struct {
	Active   int `json:"active"`
	Seeding  int `json:"seeding"`
	Waiting  int `json:"waiting"`
	Paused   int `json:"paused"`
	Stopped  int `json:"stopped"`
	Error    int `json:"error"`
	Complete int `json:"complete"`
	Total    int `json:"total"`
}

// Snapshot is one poll: what /api/state and the stream send. Global and
// Counts stay nil (sent as {}) until the first poll. Extras are the named
// sections other parts add (remote, qbittorrent, vpn...), sent at the top
// level beside the rest.
type Snapshot struct {
	TS        float64
	Downloads []*Row
	Global    *Global
	Counts    *Counts
	Aria2     map[string]any
	Rules     map[string]any
	Extras    map[string]any
}

// NewSnapshot is the empty snapshot before the first poll.
func NewSnapshot() *Snapshot {
	return &Snapshot{Downloads: []*Row{}, Aria2: map[string]any{}, Rules: map[string]any{},
		Extras: map[string]any{}}
}

// Copy is a shallow copy with its own Extras.
func (s *Snapshot) Copy() *Snapshot {
	c := *s
	c.Extras = make(map[string]any, len(s.Extras))
	for k, v := range s.Extras {
		c.Extras[k] = v
	}
	return &c
}

// Extra is a named section, nil if there is none.
func (s *Snapshot) Extra(name string) any { return s.Extras[name] }

// SetExtra sets a named section.
func (s *Snapshot) SetExtra(name string, v any) {
	if s.Extras == nil {
		s.Extras = map[string]any{}
	}
	s.Extras[name] = v
}

// Aria2Only is the snapshot as aria2 alone sees it: no other engine's rows.
func (s *Snapshot) Aria2Only() *Snapshot {
	out := s.Copy()
	out.Downloads = []*Row{}
	for _, r := range s.Downloads {
		if r.Engine == EngineAria2 {
			out.Downloads = append(out.Downloads, r)
		}
	}
	return out
}

// Map is the API form.
func (s *Snapshot) Map() map[string]any {
	m := make(map[string]any, len(s.Extras)+6)
	for k, v := range s.Extras {
		m[k] = v
	}
	m["ts"] = s.TS
	downloads := s.Downloads
	if downloads == nil {
		downloads = []*Row{}
	}
	m["downloads"] = downloads
	if s.Global != nil {
		m["global"] = s.Global
	} else {
		m["global"] = map[string]any{}
	}
	if s.Counts != nil {
		m["counts"] = s.Counts
	} else {
		m["counts"] = map[string]any{}
	}
	m["aria2"], m["rules"] = orEmpty(s.Aria2), orEmpty(s.Rules)
	return m
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// MarshalJSON sends Map.
func (s *Snapshot) MarshalJSON() ([]byte, error) { return marshal(s.Map()) }

// marshal is json.Marshal without HTML escaping: the caller's encoder
// decides that.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
