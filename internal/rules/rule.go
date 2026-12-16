package rules

import (
	"regexp"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// Rule is one rule as the engine reads it. The config and the API keep the
// rule as written; Parse makes this from it, with the defaults and coercions
// the engine has always applied.
type Rule struct {
	Name string
	// Active: named and not switched off (a missing "enabled" is on).
	Active bool
	Action string
	When   When
	// Finish: fires once when a download finishes (when: {event: finished}).
	Finish bool
	// Copied: fires once when a download has been copied here from the phone
	// (when: {event: copied}).
	Copied bool

	Cooldown     float64 // cooldown_seconds
	MaxTriggers  int     // max_triggers, 0 = no limit
	ResumeAfter  float64 // resume_after_seconds (pause_resume), default 1.5
	PreserveSlot bool    // preserve_slot (pause_resume), default on
	Force        bool    // force (stop)
	// Options for set_option, as written.
	Options       map[string]any
	DeleteArchive bool   // delete_archive (extract)
	Command       string // command (run)
}

// When is a rule's conditions. A nil pointer is a condition the rule does not
// set; a set one that is not a number reads 0.
type When struct {
	Statuses         []string // default active
	MinAge           float64  // min_age_seconds
	ForSeconds       float64
	SpeedBelow       *float64
	SpeedAbove       *float64
	ConnectionsBelow *int64
	MinProgress      *float64
	MaxProgress      *float64
	MinSize          *int64
	TorrentOnly      bool
	HTTPOnly         bool
	Kinds            []string // finish rules: file types; nil = any
	SpeedSource      string   // "" = the global setting
	// NamePattern is name_matches; NameRE is nil when it does not compile
	// (then nothing matches).
	NamePattern string
	NameRE      *regexp.Regexp
}

// Parse reads a rule as written.
func Parse(m map[string]any) *Rule {
	r := &Rule{
		Active:        pyx.Truthy(m["name"]),
		Action:        pyx.StrOr(m["action"], "log_only"),
		Cooldown:      num(m["cooldown_seconds"]),
		MaxTriggers:   int(pyx.IntOr(orZero(m["max_triggers"]), 0)),
		ResumeAfter:   1.5,
		PreserveSlot:  true,
		Force:         pyx.Truthy(m["force"]),
		Options:       pyx.M(m["options"]),
		DeleteArchive: pyx.Truthy(m["delete_archive"]),
		Command:       pyx.StrOr(orNil(m["command"]), ""),
		Finish:        IsFinishRule(m),
		Copied:        IsCopiedRule(m),
	}
	if r.Active {
		r.Name = pyx.Str(m["name"])
	}
	if v, has := m["enabled"]; has && !pyx.Truthy(v) {
		r.Active = false
	}
	if v, ok := m["resume_after_seconds"]; ok {
		r.ResumeAfter = num(v)
	}
	if v, ok := m["preserve_slot"]; ok {
		r.PreserveSlot = pyx.Truthy(v)
	}
	r.When = parseWhen(pyx.M(m["when"]))
	return r
}

func parseWhen(w map[string]any) When {
	out := When{
		MinAge:      num(w["min_age_seconds"]),
		ForSeconds:  num(w["for_seconds"]),
		TorrentOnly: pyx.Truthy(w["torrent_only"]),
		HTTPOnly:    pyx.Truthy(w["http_only"]),
	}
	for _, s := range pyx.L(w["statuses"]) {
		if s, ok := s.(string); ok {
			out.Statuses = append(out.Statuses, s)
		}
	}
	if len(pyx.L(w["statuses"])) == 0 {
		out.Statuses = []string{"active"}
	}
	if kinds := pyx.L(w["kinds"]); len(kinds) > 0 {
		out.Kinds = []string{}
		for _, k := range kinds {
			if k, ok := k.(string); ok {
				out.Kinds = append(out.Kinds, k)
			}
		}
	}
	float := func(key string) *float64 {
		if v, ok := w[key]; ok {
			f := pyx.FloatOr(v, 0)
			return &f
		}
		return nil
	}
	integer := func(key string) *int64 {
		if v, ok := w[key]; ok {
			n := pyx.IntOr(v, 0)
			return &n
		}
		return nil
	}
	out.SpeedBelow, out.SpeedAbove = float("speed_below"), float("speed_above")
	out.MinProgress, out.MaxProgress = float("min_progress"), float("max_progress")
	out.ConnectionsBelow, out.MinSize = integer("connections_below"), integer("min_size")
	if v := w["speed_source"]; pyx.Truthy(v) {
		out.SpeedSource = pyx.Str(v)
	}
	if p := w["name_matches"]; pyx.Truthy(p) {
		out.NamePattern = pyx.Str(p)
		out.NameRE, _ = regexp.Compile(out.NamePattern)
	}
	return out
}

// nameOK: the name matches name_matches, or the rule sets none.
func (w *When) nameOK(name string) bool {
	if w.NamePattern == "" {
		return true
	}
	return w.NameRE != nil && w.NameRE.MatchString(name)
}
